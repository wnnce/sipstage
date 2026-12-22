package engine

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wnnce/sipstage/internal/engine/port"

	"github.com/wnnce/sipstage/pkg/audio"
	"github.com/wnnce/sipstage/pkg/logging"
	"github.com/wnnce/sipstage/pkg/sipstage"
)

const (
	// byeTimeout bounds the wrap-up work done after a call's ctx is cancelled.
	byeTimeout = 5 * time.Second
	// reofferTimeout bounds how long a re-INVITE waits for the call loop.
	reofferTimeout = 2 * time.Second
	// inboundRequestTimeout bounds how long an inbound in-dialog SIP request
	// waits for Call.Respond before answering 501.
	inboundRequestTimeout = 10 * time.Second
)

// Call is one SIP dialog, inbound (call_inbound.go) or outbound
// (call_outbound.go). A single loop goroutine owns its state; public methods
// hand closures to the loop with do. The state itself is an atomic so other
// goroutines can read it without a round trip.
type Call struct {
	ctx    context.Context
	cancel context.CancelCauseFunc
	done   chan struct{}

	id      string
	info    sipstage.CallInfo
	session *Session
	ops     chan func()

	// dialog is the SIP side common to both directions; exactly one of in
	// and out is set as well.
	dialog port.Dialog
	in     port.InboundDialog
	out    port.OutboundDialog

	// Outbound only: the result of the INVITE and how long to wait for it.
	answers     chan answerResult
	ringTimeout time.Duration
	// Inbound only: the outcome of our 2xx, once its ACK arrived or not.
	acks chan ackResult
	// sip tracks SIP work done off the loop (2xx and final responses, a
	// late BYE); the dialog stays open until it is done.
	sip sync.WaitGroup
	// srtp is the media encryption policy, set before media is created.
	srtp sipstage.SRTPMode

	state   atomic.Int32 // index into callStates
	frames  chan sipstage.AudioFrame
	dropped atomic.Uint64

	// media is set before the state becomes answered or early is set (at
	// dial time for outbound calls); readers check those first, so the
	// atomic stores order the two.
	media port.Media
	// early is set once media flows before the answer (early media). It is
	// orthogonal to the SIP state, which goes on as usual.
	early atomic.Bool
	// localSDP is our answer to an inbound offer, for the 183 and the 200.
	localSDP []byte

	// byeHeaders are the Hangup headers for the BYE; the answer goroutine
	// may send that BYE, hence the atomic.
	byeHeaders atomic.Pointer[[]sipstage.Header]

	// infos queues DTMF to send by INFO; sendInfos, started on first use,
	// drains it.
	infoOnce sync.Once
	infos    chan sipstage.DTMFRequest

	// Pending inbound in-dialog requests awaiting Call.Respond.
	reqMu       sync.Mutex
	reqSeq      uint64
	pendingReqs map[string]chan sipstage.SIPRespondRequest

	// Owned by the loop goroutine.
	acted   bool // inbound: ring, answer, reject, ignore or challenge was requested
	ignored bool // inbound: call.ignore requested; never send a final response
	// established: the dialog is confirmed (2xx and ACK), so ending the call
	// takes a BYE.
	established bool
	// finalCode and finalReason are the non-2xx final response sent or
	// received, if any.
	finalCode   int
	finalReason string
	answeredAt  time.Time
	recording   port.Recording
}

var _ sipstage.Call = (*Call)(nil)

var callStates = [...]sipstage.CallState{
	sipstage.StateDialing, sipstage.StateIncoming, sipstage.StateRinging,
	sipstage.StateRinging, // answering: our 2xx waits for its ACK
	sipstage.StateAnswered, sipstage.StateEnded,
}

const (
	stateDialing int32 = iota
	stateIncoming
	stateRinging
	stateAnswering
	stateAnswered
	stateEnded
)

// newCallBase builds a call that is not yet started.
func newCallBase(s *Session, info sipstage.CallInfo, initial int32) *Call {
	id := newID("c")
	info.ID = id
	ctx, cancel := context.WithCancelCause(s.ctx)
	ctx = logging.WithAttrs(ctx, slog.String("call_id", id), slog.String("number", info.Number))
	c := &Call{
		ctx:     ctx,
		cancel:  cancel,
		done:    make(chan struct{}),
		id:      id,
		info:    info,
		session: s,
		ops:     make(chan func()),
		frames:  make(chan sipstage.AudioFrame, s.engine.cfg.Calls.FrameBuffer),
	}
	c.state.Store(initial)
	return c
}

// start emits the call's first event, wires SIP tracing and runs the loop.
func (c *Call) start(first sipstage.Event) {
	s := c.session
	s.engine.callsActive.Add(1)
	s.engine.callsTotal.Add(1)
	s.emit(first)
	if s.opts.SIPTrace {
		c.dialog.Trace(func(m sipstage.SIPMessage) {
			m.CallID = c.id
			m.At = s.now()
			s.emit(&m)
		})
	} else {
		c.dialog.Trace(nil) // drop what the SIP layer buffered for us
	}
	c.dialog.Handle(port.DialogHandlers{
		Reoffer: c.reoffer,
		DTMF:    c.onDTMF,
		Refer:   c.onRefer,
		Request: c.onRequest,
		LocalSDP: func() []byte {
			if c.media != nil {
				return c.media.LocalSDP()
			}
			return nil
		},
	})
	s.engine.wg.Go(c.loop)
}

// ID implements sipstage.Call.
func (c *Call) ID() string { return c.id }

// Info implements sipstage.Call.
func (c *Call) Info() sipstage.CallInfo { return c.info }

// State implements sipstage.Call.
func (c *Call) State() sipstage.CallState {
	s := c.state.Load()
	if c.early.Load() && s != stateAnswered && s != stateEnded {
		return sipstage.StateEarly
	}
	return callStates[s]
}

// Done implements sipstage.Call.
func (c *Call) Done() <-chan struct{} { return c.done }

// Audio implements sipstage.Call.
func (c *Call) Audio() <-chan sipstage.AudioFrame { return c.frames }

// Hangup implements sipstage.Call. Headers go on the BYE, or on the 480 of
// an inbound call that was not answered; CANCEL carries none.
func (c *Call) Hangup(ctx context.Context, headers ...sipstage.Header) error {
	return c.do(ctx, func() error {
		switch s := c.state.Load(); {
		case s == stateAnswered || s == stateAnswering:
			c.log().InfoContext(c.ctx, "local hangup requested")
			c.byeHeaders.Store(&headers)
			c.cancel(errLocalHangup)
		case c.in != nil:
			c.reject(480, "Temporarily Unavailable", headers, errLocalHangup)
		default:
			// The INVITE waiter sees the cancellation and sends CANCEL.
			c.log().InfoContext(c.ctx, "cancelling outbound call before answer")
			c.cancel(errLocalHangup)
		}
		return nil
	})
}

// SendAudio implements sipstage.Call.
func (c *Call) SendAudio(_ context.Context, frame sipstage.AudioFrame) error {
	m, err := c.liveMedia()
	if err != nil {
		return err
	}
	return m.Send(frame)
}

// Mark implements sipstage.Call.
func (c *Call) Mark(_ context.Context, name string) error {
	m, err := c.liveMedia()
	if err != nil {
		return err
	}
	m.Mark(name)
	return nil
}

// ClearAudio implements sipstage.Call.
func (c *Call) ClearAudio(context.Context) error {
	m, err := c.liveMedia()
	if err != nil {
		return err
	}
	m.Clear()
	c.log().DebugContext(c.ctx, "uplink queue cleared")
	return nil
}

// Play implements sipstage.Call.
func (c *Call) Play(_ context.Context, req sipstage.PlayRequest) error {
	m, err := c.liveMedia()
	if err != nil {
		return err
	}
	assets := c.session.engine.deps.Assets
	if assets == nil {
		return fmt.Errorf("engine: assets are not configured: %w", sipstage.ErrInvalidArgument)
	}
	clip, err := assets.LoadAsset(c.session.Owner(), req.AssetID)
	if err != nil {
		return err
	}
	m.Play(req.AssetID, clip, req.Loop)
	c.log().InfoContext(c.ctx, "play started", "asset_id", req.AssetID, "loop", req.Loop, "duration", clip.Duration())
	return nil
}

// DetectSpeech implements sipstage.Call.
func (c *Call) DetectSpeech(_ context.Context, cfg *audio.SpeechConfig) error {
	if cfg != nil {
		if err := cfg.Validate(); err != nil {
			return fmt.Errorf("engine: %w: %w", sipstage.ErrInvalidArgument, err)
		}
	}
	m, err := c.liveMedia()
	if err != nil {
		return err
	}
	m.DetectSpeech(cfg)
	c.log().InfoContext(c.ctx, "speech detection changed", "enabled", cfg != nil)
	return nil
}

// StartRecording implements sipstage.Call.
func (c *Call) StartRecording(ctx context.Context, req sipstage.RecordRequest) error {
	return c.do(ctx, func() error { return c.startRecording(req) })
}

// StopRecording implements sipstage.Call.
func (c *Call) StopRecording(ctx context.Context) error {
	return c.do(ctx, c.stopRecording)
}

// do runs fn on the loop goroutine and returns its error.
func (c *Call) do(ctx context.Context, fn func() error) error {
	errc := make(chan error, 1)
	select {
	case c.ops <- func() { errc <- fn() }:
	case <-ctx.Done():
		return ctx.Err()
	case <-c.ctx.Done():
		return sipstage.ErrCallEnded
	}
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// loop owns the call state until the call ends. Channels that do not apply
// to the call's direction or state stay nil and never fire.
func (c *Call) loop() {
	defer c.finish()

	cfg := c.session.engine.cfg.Calls
	maxDuration := time.NewTimer(cfg.MaxDuration)
	defer maxDuration.Stop()

	var dialogDone <-chan struct{}
	var unattended, ringTimeout <-chan time.Time
	if c.in != nil {
		dialogDone = c.dialog.Done()
		if p := c.session.opts.Unattended; p.After > 0 {
			t := time.NewTimer(p.After)
			defer t.Stop()
			unattended = t.C
		}
	} else {
		// An outbound dialog only matters once answered; until then the
		// INVITE result arrives on c.answers.
		t := time.NewTimer(c.ringTimeout)
		defer t.Stop()
		ringTimeout = t.C
	}

	for {
		select {
		case <-c.ctx.Done():
			return
		case <-dialogDone:
			c.cancel(c.remoteCause())
			return
		case op := <-c.ops:
			op()
		case r := <-c.acks:
			c.onAck(r)
		case r := <-c.answers:
			if c.onAnswer(r) {
				dialogDone, ringTimeout = c.dialog.Done(), nil
			}
		case <-unattended:
			if !c.acted {
				p := c.session.opts.Unattended
				c.log().InfoContext(c.ctx, "call unattended, rejecting", "after", p.After, "code", p.Code)
				c.reject(p.Code, "Unattended", nil, errUnattended)
			}
		case <-ringTimeout:
			c.log().InfoContext(c.ctx, "outbound call not answered in time, cancelling", "timeout", c.ringTimeout)
			c.cancel(errNoAnswer)
		case <-maxDuration.C:
			c.log().WarnContext(c.ctx, "max call duration reached", "max", cfg.MaxDuration)
			c.cancel(errMaxDuration)
		}
	}
}

// mediaOptions configures the media of this call.
func (c *Call) mediaOptions() port.MediaOptions {
	return port.MediaOptions{
		Epoch:         c.session.epoch,
		Downlink:      c.session.opts.Audio,
		Codecs:        c.session.opts.Codecs,
		Timeout:       c.session.opts.MediaTimeout,
		StatsInterval: c.session.engine.cfg.Calls.StatsInterval,
		RTCPInterval:  c.session.engine.cfg.Calls.RTCPInterval,
		OnFrame:       c.deliver,
		OnEvent:       c.emitMedia,
		SRTP:          c.srtp,
	}
}

// markAnswered starts media, unless early media did, and reports the
// answer. Loop goroutine only.
func (c *Call) markAnswered() {
	c.answeredAt = time.Now()
	c.state.Store(stateAnswered)
	c.media.Start()
	info := c.mediaInfo()
	c.log().InfoContext(c.ctx, "call answered", "codec", info.Codec, "srtp", info.SRTP,
		"local_media", info.LocalMedia, "remote_media", info.RemoteMedia, "early_media", c.early.Load())
	c.session.emit(&sipstage.CallAnswered{EventHeader: sipstage.EventHeader{At: c.session.now(), CallID: c.id}, MediaInfo: info})
}

// startEarly starts media before the answer and reports it. Loop
// goroutine only; the media has its SDP answer.
func (c *Call) startEarly() {
	c.media.Start()
	c.early.Store(true)
	info := c.mediaInfo()
	c.log().InfoContext(c.ctx, "early media", "codec", info.Codec, "srtp", info.SRTP,
		"local_media", info.LocalMedia, "remote_media", info.RemoteMedia)
	c.session.emit(&sipstage.CallEarlyMedia{EventHeader: sipstage.EventHeader{At: c.session.now(), CallID: c.id}, MediaInfo: info})
}

func (c *Call) mediaInfo() sipstage.MediaInfo {
	return sipstage.MediaInfo{
		Codec:       c.media.Codec(),
		LocalMedia:  c.media.LocalAddr(),
		RemoteMedia: c.media.RemoteAddr(),
		SRTP:        c.media.SRTP(),
	}
}

func (c *Call) startRecording(req sipstage.RecordRequest) error {
	if _, err := c.liveMedia(); err != nil {
		return c.stateError("record")
	}
	store := c.session.engine.deps.Recordings
	if store == nil {
		return fmt.Errorf("engine: recordings are not configured: %w", sipstage.ErrInvalidArgument)
	}
	if c.recording != nil {
		return fmt.Errorf("engine: already recording: %w", sipstage.ErrInvalidState)
	}
	retention := req.Retention
	if retention <= 0 {
		retention = c.session.engine.cfg.Calls.RecordingRetention
	}
	rec, err := store.CreateRecording(c.session.Owner(), c.id, retention)
	if err != nil {
		return fmt.Errorf("engine: create recording: %w: %w", sipstage.ErrInternal, err)
	}
	if err := c.media.StartRecording(rec); err != nil {
		rec.Abort()
		return fmt.Errorf("engine: start recording: %w: %w", sipstage.ErrInternal, err)
	}
	c.recording = rec
	c.log().InfoContext(c.ctx, "recording started", "recording_id", rec.ID(), "retention", retention)
	return nil
}

func (c *Call) stopRecording() error {
	rec := c.recording
	if rec == nil {
		return fmt.Errorf("engine: not recording: %w", sipstage.ErrInvalidState)
	}
	c.recording = nil
	d, err := c.media.StopRecording()
	if err == nil {
		err = rec.Commit(d)
	}
	if err != nil {
		rec.Abort()
		c.log().ErrorContext(c.ctx, "recording failed", "recording_id", rec.ID(), "err", err)
		return fmt.Errorf("engine: finish recording: %w: %w", sipstage.ErrInternal, err)
	}
	c.log().InfoContext(c.ctx, "recording ready", "recording_id", rec.ID(), "duration", d)
	c.session.emit(&sipstage.RecordingReady{
		EventHeader: sipstage.EventHeader{At: c.session.now(), CallID: c.id},
		RecordingID: rec.ID(),
		Duration:    d,
	})
	return nil
}

// finish runs once on the loop goroutine after the ctx is cancelled. The ctx
// is already done, so SIP wrap-up uses a detached ctx with a timeout.
func (c *Call) finish() {
	cause := context.Cause(c.ctx)
	ctx, cancel := context.WithTimeout(context.WithoutCancel(c.ctx), byeTimeout)
	defer cancel()

	state := c.state.Load()
	answered := state == stateAnswered
	switch {
	case c.established && !errors.Is(cause, errRemoteHangup):
		c.bye(ctx)
	case state == stateAnswering:
		// The answer goroutine sends the BYE once the ACK is in.
	case c.in != nil && !answered && c.finalCode == 0 && !c.ignored && !errors.Is(cause, errRemoteCancel):
		c.respondFinal(480, "Temporarily Unavailable", nil)
	case c.out != nil && !c.established:
		c.dropLateAnswer(ctx)
	}

	var stats sipstage.RTPStats
	var duration time.Duration
	if c.recording != nil {
		_ = c.stopRecording() // logged inside
	}
	if answered {
		duration = time.Since(c.answeredAt)
	}
	if c.media != nil {
		stats = c.media.Stats()
		c.media.Close()
		c.session.mediaCall.CompareAndSwap(c, nil)
	}
	if c.out != nil {
		c.out.Close()
	}
	stats.Dropped = c.dropped.Load()
	close(c.frames)

	c.state.Store(stateEnded)
	name := causeName(cause)
	code, reason := c.finalCode, c.finalReason
	if answered {
		code, reason = 0, ""
	}
	c.session.emit(&sipstage.CallEnded{
		EventHeader: sipstage.EventHeader{At: c.session.now(), CallID: c.id},
		Cause:       name,
		Code:        code,
		Reason:      reason,
		Duration:    duration,
		Stats:       stats,
	})
	c.session.removeCall(c.id)
	e := c.session.engine
	e.callsActive.Add(-1)
	e.callsEnded[name].Add(1)
	c.log().InfoContext(ctx, "call ended",
		"direction", c.info.Direction, "cause", name, "code", code, "duration", duration.Round(time.Millisecond),
		"rx_packets", stats.RxPackets, "rx_lost", stats.RxLost, "tx_packets", stats.TxPackets,
		"dropped", stats.Dropped, "detail", cause.Error())
	close(c.done)
}

// bye ends the established dialog with the Hangup headers, if any.
func (c *Call) bye(ctx context.Context) {
	var headers []sipstage.Header
	if h := c.byeHeaders.Load(); h != nil {
		headers = *h
	}
	if err := c.dialog.Bye(ctx, headers); err != nil {
		c.log().WarnContext(ctx, "send BYE failed", "err", err)
	}
}

// deliver hands a downlink frame to the consumer, dropping the oldest frame
// when the queue is full. Only the media receive goroutine calls it. A frame
// that is dropped is released: nobody else holds it.
func (c *Call) deliver(f sipstage.AudioFrame) {
	select {
	case c.frames <- f:
		return
	default:
	}
	select {
	case old := <-c.frames:
		old.Release()
		c.dropped.Add(1)
	default:
	}
	select {
	case c.frames <- f:
	default:
		f.Release()
	}
}

// Hold implements sipstage.Call.
func (c *Call) Hold(ctx context.Context) error { return c.setHold(ctx, true) }

// Unhold implements sipstage.Call.
func (c *Call) Unhold(ctx context.Context) error { return c.setHold(ctx, false) }

func (c *Call) setHold(ctx context.Context, hold bool) error {
	var offer []byte
	if err := c.do(ctx, func() error {
		if c.state.Load() != stateAnswered {
			return c.stateError("hold")
		}
		var err error
		offer, err = c.media.HoldOffer(hold)
		return err
	}); err != nil {
		return err
	}
	if _, err := c.dialog.Reinvite(ctx, offer, nil); err != nil {
		return fmt.Errorf("engine: hold reinvite: %w: %w", sipstage.ErrInternal, err)
	}
	return c.do(ctx, func() error {
		if c.media != nil {
			c.media.ApplyHold(hold, offer)
		}
		return nil
	})
}

// Refer implements sipstage.Call.
func (c *Call) Refer(ctx context.Context, req sipstage.ReferRequest) error {
	target := strings.TrimSpace(req.ReferTo)
	if target == "" {
		return fmt.Errorf("engine: refer_to is required: %w", sipstage.ErrInvalidArgument)
	}
	if err := c.do(ctx, func() error {
		if c.state.Load() != stateAnswered {
			return c.stateError("refer")
		}
		return nil
	}); err != nil {
		return err
	}
	if err := c.dialog.Refer(ctx, target, req.Headers); err != nil {
		return fmt.Errorf("engine: refer: %w: %w", sipstage.ErrInternal, err)
	}
	return nil
}

// Request implements sipstage.Call.
func (c *Call) Request(ctx context.Context, req sipstage.SIPRequest) (sipstage.SIPResponse, error) {
	if strings.TrimSpace(req.Method) == "" {
		return sipstage.SIPResponse{}, fmt.Errorf("engine: method is required: %w", sipstage.ErrInvalidArgument)
	}
	if err := c.do(ctx, func() error {
		if c.state.Load() != stateAnswered {
			return c.stateError("request")
		}
		return nil
	}); err != nil {
		return sipstage.SIPResponse{}, err
	}
	res, err := c.dialog.Request(ctx, req)
	if err != nil {
		return sipstage.SIPResponse{}, fmt.Errorf("engine: request: %w: %w", sipstage.ErrInternal, err)
	}
	return res, nil
}

// Respond implements sipstage.Call.
func (c *Call) Respond(_ context.Context, req sipstage.SIPRespondRequest) error {
	if req.RequestID == "" {
		return fmt.Errorf("engine: request_id is required: %w", sipstage.ErrInvalidArgument)
	}
	if req.Code < 100 || req.Code > 699 {
		return fmt.Errorf("engine: respond code %d: %w", req.Code, sipstage.ErrInvalidArgument)
	}
	c.reqMu.Lock()
	ch, ok := c.pendingReqs[req.RequestID]
	if ok {
		delete(c.pendingReqs, req.RequestID)
	}
	c.reqMu.Unlock()
	if !ok {
		return fmt.Errorf("engine: request %s: %w", req.RequestID, sipstage.ErrNotFound)
	}
	ch <- req
	return nil
}

func (c *Call) onRefer(referTo string, headers map[string][]string) {
	_ = c.do(c.ctx, func() error {
		c.session.emit(&sipstage.CallRefer{
			EventHeader: sipstage.EventHeader{At: c.session.now(), CallID: c.id},
			ReferTo:     referTo,
			Headers:     headers,
		})
		return nil
	})
}

func (c *Call) onRequest(ctx context.Context, req port.InboundRequest) sipstage.SIPRespondRequest {
	c.reqMu.Lock()
	if c.pendingReqs == nil {
		c.pendingReqs = make(map[string]chan sipstage.SIPRespondRequest)
	}
	c.reqSeq++
	id := "req_" + strconv.FormatUint(c.reqSeq, 10)
	ch := make(chan sipstage.SIPRespondRequest, 1)
	c.pendingReqs[id] = ch
	c.reqMu.Unlock()

	defer func() {
		c.reqMu.Lock()
		delete(c.pendingReqs, id)
		c.reqMu.Unlock()
	}()

	if err := c.do(c.ctx, func() error {
		c.session.emit(&sipstage.CallRequest{
			EventHeader: sipstage.EventHeader{At: c.session.now(), CallID: c.id},
			RequestID:   id,
			Method:      req.Method,
			Headers:     req.Headers,
			ContentType: req.ContentType,
			Body:        req.Body,
		})
		return nil
	}); err != nil {
		return sipstage.SIPRespondRequest{Code: 481, Reason: "Call/Transaction Does Not Exist"}
	}

	timer := time.NewTimer(inboundRequestTimeout)
	defer timer.Stop()
	select {
	case resp := <-ch:
		return resp
	case <-c.ctx.Done():
		return sipstage.SIPRespondRequest{Code: 481, Reason: "Call/Transaction Does Not Exist"}
	case <-ctx.Done():
		return sipstage.SIPRespondRequest{Code: 501, Reason: "Not Implemented"}
	case <-timer.C:
		return sipstage.SIPRespondRequest{Code: 501, Reason: "Not Implemented"}
	}
}

// reoffer answers an SDP offer received inside the established dialog. It
// runs on the SIP goroutine and does the work on the loop.
func (c *Call) reoffer(method string, offer []byte) ([]byte, error) {
	ctx, cancel := context.WithTimeout(c.ctx, reofferTimeout)
	defer cancel()
	var answer []byte
	err := c.do(ctx, func() error {
		var err error
		if c.state.Load() != stateAnswered {
			err = fmt.Errorf("engine: offer before the call is answered: %w", sipstage.ErrInvalidState)
		} else {
			answer, err = c.media.Reoffer(offer)
		}
		c.reportReoffer(method, offerDirection(offer), err)
		return err
	})
	return answer, err
}

func offerDirection(offer []byte) string {
	if len(offer) == 0 {
		return ""
	}
	for line := range strings.Lines(string(offer)) {
		switch strings.TrimSpace(line) {
		case "a=sendrecv", "a=sendonly", "a=recvonly", "a=inactive":
			return strings.TrimPrefix(strings.TrimSpace(line), "a=")
		}
	}
	return cmp.Or("", "sendrecv")
}

// reportReoffer emits call.reoffer. Loop goroutine only: events of a call
// come from goroutines the engine waits for, never from the SIP stack's.
func (c *Call) reportReoffer(method, direction string, err error) {
	ev := &sipstage.CallReoffer{
		EventHeader: sipstage.EventHeader{At: c.session.now(), CallID: c.id},
		Method:      method,
		Accepted:    err == nil,
		Direction:   direction,
	}
	if err != nil {
		ev.Reason = err.Error()
		c.log().WarnContext(c.ctx, "offer inside the dialog refused", "method", method, "err", err)
	} else {
		c.log().InfoContext(c.ctx, "offer inside the dialog accepted", "method", method, "direction", direction)
	}
	c.session.emit(ev)
}

func (c *Call) emitMedia(e sipstage.Event) {
	e.Header().CallID = c.id
	switch ev := e.(type) {
	case *sipstage.MediaStats:
		ev.Dropped = c.dropped.Load()
	case *sipstage.MediaTimeout:
		c.log().WarnContext(c.ctx, "media timeout", "silence", ev.Silence)
	case *sipstage.MediaFirstPacket:
		c.log().InfoContext(c.ctx, "first rtp packet", "direction", ev.Direction, "at", ev.At, "remote", ev.Remote)
	}
	c.session.emit(e)
}

func (c *Call) remoteCause() error {
	if c.state.Load() == stateAnswered {
		c.log().InfoContext(c.ctx, "remote hangup")
		return errRemoteHangup
	}
	c.log().InfoContext(c.ctx, "remote cancelled before answer")
	return errRemoteCancel
}

// liveMedia returns the media of an answered call, or of one with early
// media.
func (c *Call) liveMedia() (port.Media, error) {
	switch s := c.state.Load(); {
	case s == stateAnswered:
		return c.media, nil
	case s == stateEnded:
		return nil, sipstage.ErrCallEnded
	case c.early.Load():
		return c.media, nil
	}
	return nil, fmt.Errorf("engine: call has no media yet: %w", sipstage.ErrInvalidState)
}

func (c *Call) stateError(op string) error {
	return fmt.Errorf("engine: %s in state %s: %w", op, c.State(), sipstage.ErrInvalidState)
}

func (c *Call) log() *slog.Logger { return c.session.log() }
