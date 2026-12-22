package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wnnce/sipstage/internal/engine/port"

	"github.com/stretchr/testify/require"

	"github.com/wnnce/sipstage/pkg/audio"
	"github.com/wnnce/sipstage/pkg/sipstage"
)

// fakeDialog records what the engine sends.
type fakeDialog struct {
	info sipstage.CallInfo

	mu         sync.Mutex
	reoffer    func(string, []byte) ([]byte, error)
	byeHeaders []sipstage.Header
	responses  []int
	answered   bool
	byes       int

	done     chan struct{}
	doneOnce sync.Once

	// ack, when set, holds Answer until it is closed (the ACK arrives);
	// finalAck does the same for final non-2xx responses.
	ack, finalAck chan struct{}
}

func newFakeDialog(number string) *fakeDialog {
	return &fakeDialog{
		info: sipstage.CallInfo{
			Number:    number,
			From:      "sip:caller@203.0.113.7",
			SIPCallID: "sip-call-" + number,
			Source:    netip.MustParseAddrPort("203.0.113.7:5060"),
			Transport: "udp",
		},
		done: make(chan struct{}),
	}
}

func (d *fakeDialog) Info() sipstage.CallInfo { return d.info }

// Handle keeps the handlers so tests can deliver a re-INVITE.
func (d *fakeDialog) Handle(h port.DialogHandlers) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.reoffer = h.Reoffer
}

func (d *fakeDialog) reofferHandler() func(string, []byte) ([]byte, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.reoffer
}
func (d *fakeDialog) Offer() []byte { return []byte("offer") }

func (d *fakeDialog) Respond(code int, _ string, _ []sipstage.Header) error {
	d.mu.Lock()
	d.responses = append(d.responses, code)
	d.mu.Unlock()
	if code >= 300 {
		if d.finalAck != nil {
			<-d.finalAck
		}
		d.end()
	}
	return nil
}

func (d *fakeDialog) EarlyMedia([]byte, []sipstage.Header) error { return d.Respond(183, "", nil) }

func (d *fakeDialog) Answer([]byte, []sipstage.Header) error {
	d.mu.Lock()
	d.answered = true
	d.mu.Unlock()
	if d.ack != nil {
		<-d.ack
	}
	return nil
}

func (d *fakeDialog) Bye(_ context.Context, headers []sipstage.Header) error {
	d.mu.Lock()
	d.byes++
	d.byeHeaders = headers
	d.mu.Unlock()
	d.end()
	return nil
}

func (d *fakeDialog) Done() <-chan struct{} { return d.done }
func (d *fakeDialog) SendDTMF(context.Context, rune, time.Duration) error {
	return nil
}
func (d *fakeDialog) Reinvite(_ context.Context, sdp []byte, _ []sipstage.Header) ([]byte, error) {
	return sdp, nil
}
func (d *fakeDialog) Refer(context.Context, string, []sipstage.Header) error { return nil }
func (d *fakeDialog) Request(context.Context, sipstage.SIPRequest) (sipstage.SIPResponse, error) {
	return sipstage.SIPResponse{Code: 200, Reason: "OK"}, nil
}
func (d *fakeDialog) Trace(func(sipstage.SIPMessage)) {}
func (d *fakeDialog) end()                            { d.doneOnce.Do(func() { close(d.done) }) }

func (d *fakeDialog) snapshot() (responses []int, answered bool, byes int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]int(nil), d.responses...), d.answered, d.byes
}

// fakeMedia satisfies Media without sockets.
type fakeMedia struct {
	opts port.MediaOptions

	mu      sync.Mutex
	sent    int
	marks   []string
	cleared int
	closed  bool
}

type fakeMediaFactory struct {
	mu     sync.Mutex
	medias []*fakeMedia
}

func (f *fakeMediaFactory) NewMedia(_ context.Context, opts port.MediaOptions) (port.Media, error) {
	m := &fakeMedia{opts: opts}
	f.mu.Lock()
	f.medias = append(f.medias, m)
	f.mu.Unlock()
	return m, nil
}

func (m *fakeMedia) Answer([]byte) ([]byte, error) { return []byte("answer"), nil }
func (m *fakeMedia) Offer() ([]byte, error)        { return []byte("offer"), nil }
func (m *fakeMedia) Accept([]byte) error           { return nil }
func (m *fakeMedia) Reoffer(offer []byte) ([]byte, error) {
	if string(offer) == "hold" {
		return nil, errors.New("hold is not supported")
	}
	return []byte("answer"), nil
}
func (m *fakeMedia) HoldOffer(bool) ([]byte, error) { return []byte("offer"), nil }
func (m *fakeMedia) ApplyHold(bool, []byte)         {}
func (m *fakeMedia) LocalSDP() []byte               { return []byte("answer") }
func (m *fakeMedia) Start()                         {}
func (m *fakeMedia) Codec() string                  { return "PCMA" }
func (m *fakeMedia) SRTP() bool                     { return m.opts.SRTP == sipstage.SRTPRequired }
func (m *fakeMedia) LocalAddr() string              { return "192.0.2.1:20000" }
func (m *fakeMedia) RemoteAddr() string             { return "203.0.113.7:30000" }
func (m *fakeMedia) Mark(name string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.marks = append(m.marks, name)
}

func (m *fakeMedia) Clear() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cleared++
}

func (m *fakeMedia) Play(string, port.Clip, bool) {}

func (m *fakeMedia) SendDTMF(string, time.Duration, time.Duration) error { return nil }
func (m *fakeMedia) DetectSpeech(*audio.SpeechConfig) {
}
func (m *fakeMedia) StartRecording(io.WriteSeeker) error   { return nil }
func (m *fakeMedia) StopRecording() (time.Duration, error) { return time.Second, nil }
func (m *fakeMedia) Stats() sipstage.RTPStats              { return sipstage.RTPStats{RxPackets: 7} }

func (m *fakeMedia) Send(sipstage.AudioFrame) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sent++
	return nil
}

func (m *fakeMedia) Close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closed = true
}

// fakeOutDialog is an outbound dialog driven by the test: each value sent
// on steps is a status code the remote "responds" with.
type fakeOutDialog struct {
	info  sipstage.CallInfo
	steps chan int
	// ignoreCancel keeps WaitAnswer waiting for a final response after the
	// call is given up, like a 200 that crosses the CANCEL.
	ignoreCancel bool

	mu        sync.Mutex
	cancelled bool
	acked     bool
	byes      int
	closed    bool

	done     chan struct{}
	doneOnce sync.Once
}

func (d *fakeOutDialog) Info() sipstage.CallInfo         { return d.info }
func (d *fakeOutDialog) Done() <-chan struct{}           { return d.done }
func (d *fakeOutDialog) Trace(func(sipstage.SIPMessage)) {}
func (d *fakeOutDialog) Handle(port.DialogHandlers)      {}
func (d *fakeOutDialog) SendDTMF(context.Context, rune, time.Duration) error {
	return nil
}
func (d *fakeOutDialog) Reinvite(_ context.Context, sdp []byte, _ []sipstage.Header) ([]byte, error) {
	return sdp, nil
}
func (d *fakeOutDialog) Refer(context.Context, string, []sipstage.Header) error { return nil }
func (d *fakeOutDialog) Request(context.Context, sipstage.SIPRequest) (sipstage.SIPResponse, error) {
	return sipstage.SIPResponse{Code: 200, Reason: "OK"}, nil
}
func (d *fakeOutDialog) end() { d.doneOnce.Do(func() { close(d.done) }) }

func (d *fakeOutDialog) WaitAnswer(ctx context.Context, onProgress func(int, string, []byte)) ([]byte, error) {
	cancelled := ctx.Done()
	if d.ignoreCancel {
		cancelled = nil
	}
	for {
		select {
		case <-cancelled:
			d.mu.Lock()
			d.cancelled = true
			d.mu.Unlock()
			return nil, ctx.Err()
		case code := <-d.steps:
			switch {
			case code < 200:
				onProgress(code, "Progress", nil)
			case code < 300:
				return []byte("answer"), nil
			default:
				return nil, &port.RejectedError{Code: code, Reason: "Rejected"}
			}
		}
	}
}

func (d *fakeOutDialog) Ack(context.Context) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.acked = true
	return nil
}

func (d *fakeOutDialog) Bye(context.Context, []sipstage.Header) error {
	d.mu.Lock()
	d.byes++
	d.mu.Unlock()
	d.end()
	return nil
}

func (d *fakeOutDialog) Close() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.closed = true
}

func (d *fakeOutDialog) snapshot() (cancelled, acked bool, byes int, closed bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.cancelled, d.acked, d.byes, d.closed
}

// fakeDialer hands out fakeOutDialogs.
type fakeDialer struct {
	mu      sync.Mutex
	dialogs []*fakeOutDialog
	// onDial runs while the INVITE is being sent.
	onDial func()
	// ignoreCancel is copied to every dialog (see fakeOutDialog).
	ignoreCancel bool
}

func (f *fakeDialer) Dial(_ context.Context, req sipstage.DialRequest, _ []byte) (port.OutboundDialog, error) {
	d := &fakeOutDialog{
		info:         sipstage.CallInfo{RequestURI: req.Target, From: "sip:" + req.From + "@192.0.2.1", SIPCallID: "out-1"},
		steps:        make(chan int),
		done:         make(chan struct{}),
		ignoreCancel: f.ignoreCancel,
	}
	f.mu.Lock()
	f.dialogs = append(f.dialogs, d)
	f.mu.Unlock()
	if f.onDial != nil {
		f.onDial()
	}
	return d, nil
}

// Target parses sip[s]:[user@]host[:port][;transport=x] well enough for the
// tests; internal/sip has the real parser.
func (f *fakeDialer) Target(uri, proxy string) (port.DialTarget, error) {
	parse := func(raw string, requireUser bool) (port.DialTarget, error) {
		transport := sipstage.TransportUDP
		rest, ok := strings.CutPrefix(raw, "sip:")
		if !ok {
			rest, ok = strings.CutPrefix(raw, "sips:")
			transport = sipstage.TransportTLS
		}
		if !ok {
			return port.DialTarget{}, fmt.Errorf("fake: %q: %w", raw, sipstage.ErrInvalidArgument)
		}
		hostport := rest
		if _, hp, found := strings.Cut(rest, "@"); found {
			hostport = hp
		} else if requireUser {
			return port.DialTarget{}, fmt.Errorf("fake: %q: %w", raw, sipstage.ErrInvalidArgument)
		}
		hostport, params, _ := strings.Cut(hostport, ";")
		host, _, _ := strings.Cut(hostport, ":")
		if host == "" {
			return port.DialTarget{}, fmt.Errorf("fake: %q: %w", raw, sipstage.ErrInvalidArgument)
		}
		for p := range strings.SplitSeq(params, ";") {
			if v, ok := strings.CutPrefix(p, "transport="); ok {
				transport = v
			}
		}
		return port.DialTarget{Host: host, Transport: transport}, nil
	}
	target, err := parse(uri, true)
	if err != nil {
		return port.DialTarget{}, err
	}
	if proxy != "" {
		return parse(proxy, false)
	}
	return target, nil
}

func (f *fakeDialer) last() *fakeOutDialog {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.dialogs[len(f.dialogs)-1]
}

// testEngine builds an engine with fakes. Call it inside synctest.Test.
func testEngine(t *testing.T, mutate func(*Config)) (*Engine, *fakeMediaFactory) {
	e, media, _ := testEngineWithDialer(t, mutate)
	return e, media
}

func testEngineWithDialer(t *testing.T, mutate func(*Config)) (*Engine, *fakeMediaFactory, *fakeDialer) {
	t.Helper()
	cfg := Config{Numbers: DefaultNumbersConfig(), Calls: DefaultCallsConfig()}
	if mutate != nil {
		mutate(&cfg)
	}
	media, dialer := &fakeMediaFactory{}, &fakeDialer{}
	e, err := New(t.Context(), cfg, Deps{Media: media, Dialer: dialer, Logger: slog.New(slog.DiscardHandler)})
	require.NoError(t, err)
	t.Cleanup(e.Close)
	return e, media, dialer
}

var everyNumber = Principal{Name: "tester", Numbers: []string{"*"}, DialTargets: []string{"*"}}

// collect gathers the kinds of every event the session emits until it closes.
func collect(s *Session) <-chan []sipstage.Event {
	out := make(chan []sipstage.Event, 1)
	go func() {
		var events []sipstage.Event
		for e := range s.Events(context.Background(), 0) {
			events = append(events, e)
		}
		out <- events
	}()
	return out
}

func kinds(events []sipstage.Event) []string {
	out := make([]string, len(events))
	for i, e := range events {
		out[i] = e.Kind()
	}
	return out
}

// dial delivers an INVITE for number and returns the dialog and a channel
// closed when HandleInvite returns.
func dial(e *Engine, number string) (*fakeDialog, <-chan struct{}) {
	return dialWith(e, newFakeDialog(number))
}

// dialWith delivers d as an inbound INVITE.
func dialWith(e *Engine, d *fakeDialog) (*fakeDialog, <-chan struct{}) {
	returned := make(chan struct{})
	go func() {
		e.HandleInvite(d)
		close(returned)
	}()
	return d, returned
}
