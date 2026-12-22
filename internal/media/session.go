package media

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"math/rand/v2"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/emiago/diago/media"
	"github.com/pion/rtp"

	"github.com/wnnce/sipstage/internal/engine/port"
	"github.com/wnnce/sipstage/pkg/audio"
	"github.com/wnnce/sipstage/pkg/buf"
	"github.com/wnnce/sipstage/pkg/sipstage"
)

// maxPacerLag is how far the pacer may fall behind before it stops trying to
// catch up and restarts its schedule.
const maxPacerLag = 10 * audio.FrameDuration

// Session is the media of one call. Its lifetime is its ctx.
type Session struct {
	ctx       context.Context
	cancel    context.CancelFunc
	wg        sync.WaitGroup
	closeOnce sync.Once

	ms   *media.MediaSession
	opts port.MediaOptions
	log  *slog.Logger

	// Set by Answer or Accept before Start, read-only afterwards. The
	// receive goroutine owns rx and the pacer owns tx.
	spec       codecSpec
	rx, tx     codec
	rxPT, txPT uint8  // audio payload types: ours to receive, the remote's to send
	clock      uint32 // RTP clock rate
	srtp       bool   // media is encrypted
	// telephone-event, if negotiated: payload types and RTP clock.
	dtmf               bool
	dtmfRxPT, dtmfTxPT uint8
	dtmfClock          uint32
	dtmfOut            dtmfTx // the digit being sent; pacer only
	// offeredSRTP is set by Offer: an answer may use SRTP only if we offered it.
	offeredSRTP bool
	// The SDPs of the initial negotiation; Reoffer compares against them.
	localSDP  []byte
	curSDP    atomic.Pointer[[]byte]
	remoteSDP []byte

	started    atomic.Bool
	txPaused   atomic.Bool
	queue      txQueue
	txResample txResampler
	speechCfg  atomic.Pointer[audio.SpeechConfig]
	rec        atomic.Pointer[recorder]

	// ssrc identifies our stream; cname names us in RTCP.
	ssrc  uint32
	cname string
	rtcp  rtcpState

	rxPackets    atomic.Uint64
	rxLost       atomic.Uint64
	rxReordered  atomic.Uint64
	rxDuplicates atomic.Uint64
	rxJitterBits atomic.Uint64 // math.Float64bits of the jitter in ms
	rxHighest    atomic.Uint32 // extended highest sequence number (cycles << 16 | seq)
	rxBase       atomic.Uint32 // first sequence number received
	remoteSSRC   atomic.Uint32
	txPackets    atomic.Uint64
	txOctets     atomic.Uint64
	txFilled     atomic.Uint64
	lastRx       atomic.Int64 // UnixNano of the last packet; 0 before the first
}

func newSession(ctx context.Context, ms *media.MediaSession, opts port.MediaOptions, log *slog.Logger) *Session {
	ctx, cancel := context.WithCancel(ctx)
	host := ms.ExternalIP
	if host == nil {
		host = ms.Laddr.IP
	}
	return &Session{
		ctx: ctx, cancel: cancel, ms: ms, opts: opts, log: log,
		// RFC 3550 asks for a random SSRC; it is not a secret.
		ssrc:  rand.Uint32(), //nolint:gosec // G404: see above
		cname: "sipstage@" + host.String(),
	}
}

// Answer implements port.Media. It answers with one codec, the first of
// the preference that the offer contains, so the remote has no choice of
// what to send.
func (s *Session) Answer(offer []byte) ([]byte, error) {
	srtp, err := srtpUsed(s.opts.SRTP, offer, s.opts.SRTP != sipstage.SRTPOff)
	if err != nil {
		return nil, err
	}
	s.srtp = srtp
	spec, ok := pickCodec(parseAudio(offer), s.opts.Codecs)
	if !ok {
		return nil, fmt.Errorf("media: the offer has none of the codecs %v", s.preference())
	}
	s.ms.Codecs = []media.Codec{spec.sdp, media.CodecTelephoneEvent8000}
	if err := s.ms.RemoteSDP(offer, false); err != nil {
		return nil, fmt.Errorf("media: apply offer: %w", err)
	}
	if err := s.useNegotiatedCodec(); err != nil {
		return nil, err
	}
	s.localSDP, s.remoteSDP = s.ms.LocalSDP(true), offer
	s.storeLocalSDP(s.localSDP)
	return s.localSDP, nil
}

// Offer implements port.Media. Only required offers SRTP: an optional
// offer is plain so that peers without SRTP accept it.
func (s *Session) Offer() ([]byte, error) {
	s.offeredSRTP = s.opts.SRTP == sipstage.SRTPRequired
	if !s.offeredSRTP {
		s.ms.SecureRTP = 0
	}
	s.localSDP = s.ms.LocalSDP(false)
	s.storeLocalSDP(s.localSDP)
	return s.localSDP, nil
}

// Accept implements port.Media. A second answer (the 200 after early
// media) is only checked: the media already runs as first agreed.
func (s *Session) Accept(answer []byte) error {
	if s.negotiated() {
		if len(answer) == 0 {
			return nil
		}
		if reason := sameMedia(parseAudio(s.remoteSDP), parseAudio(answer), s.remotePT()); reason != "" {
			return fmt.Errorf("media: the answer changes the early media: %s: %w", reason, ErrReofferUnsupported)
		}
		return nil
	}
	srtp, err := srtpUsed(s.opts.SRTP, answer, s.offeredSRTP)
	if err != nil {
		return err
	}
	s.srtp = srtp
	if err := s.ms.RemoteSDP(answer, true); err != nil {
		return fmt.Errorf("media: apply answer: %w", err)
	}
	if err := s.useNegotiatedCodec(); err != nil {
		return err
	}
	s.remoteSDP = answer
	return nil
}

// ErrReofferUnsupported refuses an offer inside a call that would change
// the media: the RTP loops keep running with what was negotiated.
var ErrReofferUnsupported = errors.New("media: offer changes the media")

// Reoffer implements port.Media. Offers that keep the negotiated codec,
// address, profile and SRTP key are accepted (session refreshes and RFC 3264
// hold/unhold); others are refused. An empty offer returns our current SDP.
func (s *Session) Reoffer(offer []byte) ([]byte, error) {
	if !s.negotiated() {
		return nil, fmt.Errorf("media: no negotiated media: %w", ErrReofferUnsupported)
	}
	if len(offer) == 0 {
		return s.localSDP, nil
	}
	offered := parseAudio(offer)
	if reason := sameMedia(parseAudio(s.remoteSDP), offered, s.remotePT()); reason != "" {
		return nil, fmt.Errorf("media: %s: %w", reason, ErrReofferUnsupported)
	}
	ansDir := answerDirection(offered.direction)
	s.txPaused.Store(ansDir == "recvonly" || ansDir == "inactive")
	s.localSDP = sdpWithDirection(s.localSDP, ansDir)
	s.storeLocalSDP(s.localSDP)
	return s.localSDP, nil
}

// HoldOffer implements port.Media.
func (s *Session) HoldOffer(hold bool) ([]byte, error) {
	if !s.negotiated() {
		return nil, fmt.Errorf("media: hold before negotiation: %w", sipstage.ErrInvalidState)
	}
	dir := "sendrecv"
	if hold {
		dir = "sendonly"
	}
	return sdpWithDirection(s.localSDP, dir), nil
}

// ApplyHold implements port.Media.
func (s *Session) ApplyHold(_ bool, localOffer []byte) {
	s.localSDP = localOffer
	s.storeLocalSDP(localOffer)
	s.txPaused.Store(false)
}

// LocalSDP implements port.Media.
func (s *Session) LocalSDP() []byte {
	if p := s.curSDP.Load(); p != nil {
		return *p
	}
	return nil
}

func (s *Session) storeLocalSDP(sdp []byte) {
	cp := append([]byte(nil), sdp...)
	s.curSDP.Store(&cp)
}

// useNegotiatedCodec sets up the codec agreed in SDP.
func (s *Session) useNegotiatedCodec() error {
	c := media.CodecAudioFromSession(s.ms)
	spec, ok := lookupCodec(c.Name)
	if !ok {
		return fmt.Errorf("media: unsupported codec %s", c.Name)
	}
	s.spec, s.rx, s.tx = spec, spec.newCodec(), spec.newCodec()
	s.rxPT, s.txPT, s.clock = c.PayloadTypeRecv(), c.PayloadType, c.SampleRate
	s.useNegotiatedDTMF()
	return nil
}

// remotePT is the audio payload type in the remote's numbering, as its
// SDP lists it: the one we send with.
func (s *Session) remotePT() string { return strconv.Itoa(int(s.txPT)) }

// preference is the session's codec preference.
func (s *Session) preference() []string {
	if len(s.opts.Codecs) == 0 {
		return sipstage.DefaultCodecs()
	}
	return s.opts.Codecs
}

// negotiated reports whether a codec was agreed.
func (s *Session) negotiated() bool { return s.rx != nil }

// Start implements port.Media.
func (s *Session) Start() {
	if !s.negotiated() || !s.started.CompareAndSwap(false, true) {
		return
	}
	s.wg.Go(s.receiveLoop)
	s.wg.Go(s.sendLoop)
	s.wg.Go(s.rtcpLoop)
}

// Codec implements port.Media.
func (s *Session) Codec() string {
	return s.spec.name
}

// SRTP implements port.Media.
func (s *Session) SRTP() bool { return s.srtp }

// LocalAddr implements port.Media.
func (s *Session) LocalAddr() string { return publicAddr(s.ms) }

// RemoteAddr implements port.Media. It is the address from the SDP; the
// address packets really come from is reported by media.first_rx.
func (s *Session) RemoteAddr() string { return s.ms.Raddr.String() }

// Send implements port.Media.
func (s *Session) Send(f sipstage.AudioFrame) error {
	if s.ctx.Err() != nil {
		return sipstage.ErrCallEnded
	}
	if !s.negotiated() {
		return fmt.Errorf("media: send before negotiation: %w", sipstage.ErrInvalidState)
	}
	samples, err := s.txResample.toSamples(f, s.spec.rate)
	if err != nil {
		return err
	}
	s.queue.pushAudio(samples) // the queue releases it once sent
	return nil
}

// Mark implements port.Media.
func (s *Session) Mark(name string) { s.queue.pushMark(name) }

// Clear implements port.Media.
func (s *Session) Clear() {
	s.queue.clear()
	s.txResample.reset()
}

// Play implements port.Media.
func (s *Session) Play(assetID string, clip port.Clip, loop bool) {
	s.queue.pushAsset(assetID, clipAt(clip, s.spec.rate), loop)
}

// DetectSpeech implements port.Media.
func (s *Session) DetectSpeech(cfg *audio.SpeechConfig) {
	if cfg == nil {
		s.speechCfg.Store(nil)
		return
	}
	c := *cfg
	s.speechCfg.Store(&c)
}

// StartRecording implements port.Media.
func (s *Session) StartRecording(w io.WriteSeeker) error {
	if !s.negotiated() {
		return fmt.Errorf("media: record before negotiation: %w", sipstage.ErrInvalidState)
	}
	r, err := newRecorder(w, s.spec.rate)
	if err != nil {
		return err
	}
	if !s.rec.CompareAndSwap(nil, r) {
		return errors.New("media: already recording")
	}
	return nil
}

// StopRecording implements port.Media.
func (s *Session) StopRecording() (time.Duration, error) {
	r := s.rec.Swap(nil)
	if r == nil {
		return 0, errors.New("media: not recording")
	}
	return r.stop()
}

// Stats implements port.Media.
func (s *Session) Stats() sipstage.RTPStats {
	s.rtcp.mu.Lock()
	defer s.rtcp.mu.Unlock()
	return sipstage.RTPStats{
		RxPackets:      s.rxPackets.Load(),
		RxLost:         s.rxLost.Load(),
		RxReordered:    s.rxReordered.Load(),
		RxDuplicates:   s.rxDuplicates.Load(),
		RxJitterMs:     math.Float64frombits(s.rxJitterBits.Load()),
		TxPackets:      s.txPackets.Load(),
		TxFilled:       s.txFilled.Load(),
		RTCPReports:    s.rtcp.reports,
		TxLost:         s.rtcp.lost,
		TxLossFraction: s.rtcp.lossFraction,
		TxJitterMs:     s.rtcp.jitterMs,
		RTTMs:          s.rtcp.rttMs,
	}
}

// Close implements port.Media.
func (s *Session) Close() {
	s.closeOnce.Do(func() {
		s.cancel()
		if err := s.ms.Close(); err != nil {
			s.log.DebugContext(s.ctx, "close rtp sockets", "err", err)
		}
		s.wg.Wait()
	})
}

func (s *Session) emit(e sipstage.Event) {
	if s.opts.OnEvent != nil {
		s.opts.OnEvent(e)
	}
}

func (s *Session) since(t time.Time) time.Duration { return t.Sub(s.opts.Epoch) }

// receiveLoop reads RTP until the sockets are closed. The arrival time is
// taken right after the read returns; everything else is derived from it.
func (s *Session) receiveLoop() {
	buf := make([]byte, media.RTPBufSize)
	var pkt rtp.Packet
	var rx rxState
	for {
		_, err := s.ms.ReadRTP(buf, &pkt)
		now := time.Now()
		if err != nil {
			if s.ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			s.log.DebugContext(s.ctx, "rtp read failed", "err", err)
			continue
		}
		s.receive(&rx, &pkt, now)
	}
}

// rxState is owned by the receive goroutine.
type rxState struct {
	started  bool
	expected uint16
	last     uint16
	cycles   uint32 // sequence number wraps, times 1<<16

	haveTransit bool
	transit     float64
	jitter      float64 // RTP timestamp units

	detector    *audio.SpeechDetector
	detectorCfg *audio.SpeechConfig

	up   audio.Upsampler2x
	down audio.Downsampler2x

	dtmf dtmfRx
}

// receive handles one packet. Every packet of the remote's stream (audio,
// telephone-event, comfort noise) counts for the sequence statistics;
// packets of other payload types, such as RTCP sent to the RTP port, are
// not part of it and are dropped.
func (s *Session) receive(rx *rxState, pkt *rtp.Packet, now time.Time) {
	isAudio := pkt.PayloadType == s.rxPT
	isDTMF := s.dtmf && pkt.PayloadType == s.dtmfRxPT
	if !isAudio && !isDTMF && pkt.PayloadType != payloadCN {
		return
	}
	at := s.since(now)
	first := !rx.started
	lost, late, dup := rx.sequence(pkt.SequenceNumber)
	// The RTCP report reads these once rxPackets is non-zero, so they are
	// stored before it is incremented.
	if first {
		s.rxBase.Store(uint32(pkt.SequenceNumber))
		s.remoteSSRC.Store(pkt.SSRC)
	}
	s.rxHighest.Store(rx.highest())
	if s.rxPackets.Add(1) == 1 {
		remote := ""
		if s.ms.ReadRTPFromAddr != nil {
			remote = s.ms.ReadRTPFromAddr.String()
		}
		s.emit(&sipstage.MediaFirstPacket{EventHeader: sipstage.EventHeader{At: at}, Direction: "rx", Remote: remote})
	}
	s.lastRx.Store(now.UnixNano())
	if isAudio {
		s.updateJitter(rx, now, pkt.Timestamp) // events repeat their timestamp
	}

	var flags sipstage.FrameFlags
	switch {
	case dup:
		s.rxDuplicates.Add(1)
		return
	case late:
		s.rxReordered.Add(1)
		return
	case lost > 0:
		s.rxLost.Add(uint64(lost))
		flags |= sipstage.FlagGap
	}
	switch {
	case isDTMF:
		s.receiveDTMF(rx, pkt, at)
		return
	case !isAudio:
		return // comfort noise is not played out
	}
	if pkt.Marker {
		flags |= sipstage.FlagMarker
	}

	speechCfg := s.speechCfg.Load()
	rec := s.rec.Load()
	needPCM := s.opts.OnFrame != nil && (s.opts.Downlink == sipstage.AudioPCM8k || s.opts.Downlink == sipstage.AudioPCM16k)
	if speechCfg == nil && rec == nil && !needPCM {
		rx.detector, rx.detectorCfg = nil, nil
		if s.opts.OnFrame != nil && s.opts.Downlink == sipstage.AudioG711 && s.spec.passthrough != "" {
			f := sipstage.AudioFrame{
				Format: s.spec.passthrough, At: at, RTPTimestamp: pkt.Timestamp, Seq: pkt.SequenceNumber, Flags: flags,
			}
			s.opts.OnFrame(f.WithBuffer(buf.Copy(pkt.Payload)))
		}
		return
	}

	samples := decodeFrame(s.rx, s.spec, pkt.Payload)
	s.detectSpeech(rx, speechCfg, samples.Data(), at)
	if rec != nil {
		rec.received(samples.Retain())
	}
	s.deliver(rx, samples.Data(), pkt, at, flags)
	samples.Release()
}

// sequence classifies a sequence number: lost packets before it, or a late
// (reordered) or duplicate packet that should not be delivered.
func (rx *rxState) sequence(seq uint16) (lost int, late, dup bool) {
	if !rx.started {
		rx.started = true
		rx.expected, rx.last = seq+1, seq
		return 0, false, false
	}
	diff := int16(seq - rx.expected) //nolint:gosec // G115: wrap-around difference is intended
	switch {
	case diff >= 0:
		if seq < rx.last {
			rx.cycles += 1 << 16
		}
		rx.expected, rx.last = seq+1, seq
		return int(diff), false, false
	case seq == rx.last:
		return 0, false, true
	default:
		return 0, true, false
	}
}

// updateJitter applies the RFC 3550 interarrival jitter estimator.
func (s *Session) updateJitter(rx *rxState, now time.Time, ts uint32) {
	clock := float64(s.clock)
	arrival := float64(now.UnixNano()) / float64(time.Second) * clock
	transit := arrival - float64(ts)
	if rx.haveTransit {
		d := math.Abs(transit - rx.transit)
		rx.jitter += (d - rx.jitter) / 16
		s.rxJitterBits.Store(math.Float64bits(rx.jitter / clock * 1000))
	}
	rx.transit, rx.haveTransit = transit, true
}

func (s *Session) detectSpeech(rx *rxState, cfg *audio.SpeechConfig, samples []int16, at time.Duration) {
	if cfg == nil {
		rx.detector, rx.detectorCfg = nil, nil
		return
	}
	if cfg != rx.detectorCfg {
		rx.detector, rx.detectorCfg = audio.NewSpeechDetector(*cfg), cfg
	}
	edge, ok := rx.detector.Feed(samples, at, audio.FrameDuration)
	if !ok {
		return
	}
	s.emit(&sipstage.MediaSpeech{
		EventHeader: sipstage.EventHeader{At: edge.At},
		Start:       edge.Start,
		LevelDBFS:   edge.LevelDBFS,
	})
}

// deliver converts a received frame to the downlink format.
func (s *Session) deliver(rx *rxState, samples []int16, pkt *rtp.Packet, at time.Duration, flags sipstage.FrameFlags) {
	if s.opts.OnFrame == nil {
		return
	}
	f := sipstage.AudioFrame{At: at, RTPTimestamp: pkt.Timestamp, Seq: pkt.SequenceNumber, Flags: flags}
	var data *buf.Buffer[byte]
	switch s.opts.Downlink {
	case sipstage.AudioPCM8k:
		f.Format, data = sipstage.AudioPCM8k, s.pcmAt(rx, samples, audio.Rate8k)
	case sipstage.AudioPCM16k:
		f.Format, data = sipstage.AudioPCM16k, s.pcmAt(rx, samples, audio.Rate16k)
	case sipstage.AudioG711:
		if s.spec.passthrough == "" {
			return // sessions with pass-through negotiate only G.711
		}
		f.Format, data = s.spec.passthrough, buf.Copy(pkt.Payload)
	default:
		return
	}
	s.opts.OnFrame(f.WithBuffer(data)) // the consumer releases it
}

// pcmAt encodes received samples as PCM16 at rate in a pooled buffer, fusing
// stateful half-band FIR resampling with PCM16LE encoding when rates differ.
func (s *Session) pcmAt(rx *rxState, samples []int16, rate int) *buf.Buffer[byte] {
	switch {
	case rate == s.spec.rate:
		return pcmBytes(samples)
	case 2*s.spec.rate == rate:
		b := buf.Get[byte](4 * len(samples))
		b.Resize(len(rx.up.ProcessPCM16LE(b.Data()[:0], samples)))
		return b
	case s.spec.rate == 2*rate:
		b := buf.Get[byte](len(samples))
		b.Resize(len(rx.down.ProcessPCM16LE(b.Data()[:0], samples)))
		return b
	}
	panic(fmt.Sprintf("media: no resampling from %d to %d Hz", s.spec.rate, rate))
}

// pcmBytes encodes samples as little-endian PCM16 in a pooled buffer.
func pcmBytes(samples []int16) *buf.Buffer[byte] {
	b := buf.Get[byte](2 * len(samples))
	b.Resize(len(audio.EncodePCM16LE(b.Data()[:0], samples)))
	return b
}

// highest is the extended highest sequence number received.
func (rx *rxState) highest() uint32 { return rx.cycles + uint32(rx.last) }

// sendLoop sends one packet every 20 ms on an absolute schedule so timer
// jitter does not accumulate. It also drives media.timeout and media.stats.
func (s *Session) sendLoop() {
	out := &rtp.Packet{Header: rtp.Header{
		Version:     2,
		Marker:      true,
		PayloadType: s.txPT,
		// RFC 3550 asks for random start values; they are not secrets.
		SequenceNumber: uint16(rand.Uint32()), //nolint:gosec // G115, G404: see above
		Timestamp:      rand.Uint32(),         //nolint:gosec // G404: see above
		SSRC:           s.ssrc,
	}}
	silence := make([]int16, s.spec.frameSamples())
	var silencePayload []byte
	if s.spec.stateless {
		silencePayload = s.tx.encode(nil, silence)
	}
	payloadBuf := make([]byte, 0, len(silence)/s.spec.samplesPerByte)
	slot := make([]int16, s.spec.frameSamples()) // reused for every packet
	start := time.Now()
	next, lastStats := start, start
	timedOut := false
	rtcpEvery := cmp.Or(s.opts.RTCPInterval, defaultRTCPInterval)
	reports := rtcpTx{next: start.Add(rtcpEvery / 2)}

	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-timer.C:
		}
		now := time.Now()
		payloadBuf = s.sendSlot(out, slot, silence, silencePayload, payloadBuf)
		timedOut = s.checkTimeout(now, start, timedOut)
		if now.Sub(lastStats) >= s.opts.StatsInterval {
			s.emit(&sipstage.MediaStats{EventHeader: sipstage.EventHeader{At: s.since(now)}, RTPStats: s.Stats()})
			lastStats = now
		}
		if !now.Before(reports.next) {
			s.sendReport(now, out.Timestamp-s.clock/50, &reports) // the timestamp of the packet just sent
			reports.next = now.Add(rtcpEvery)
		}

		next = next.Add(audio.FrameDuration)
		if lag := now.Sub(next); lag > maxPacerLag {
			s.log.DebugContext(s.ctx, "rtp pacer fell behind, resetting schedule", "lag", lag)
			next = now.Add(audio.FrameDuration)
		}
		timer.Reset(time.Until(next))
	}
}

func (s *Session) sendSlot(out *rtp.Packet, slot, silence []int16, silencePayload, payloadBuf []byte) []byte {
	if s.txPaused.Load() {
		out.Timestamp += s.clock / 50
		return payloadBuf
	}
	t := s.queue.pop(slot)
	samples := t.samples
	switch {
	case t.hasDTMF && !t.dtmf.gap:
		samples = silence // what the recording shows for the slot
		s.sendDTMF(out, t.dtmf, &s.dtmfOut)
	case samples == nil:
		samples = silence
		if !t.hasDTMF { // a DTMF gap is silence on purpose
			s.txFilled.Add(1)
		}
		if silencePayload != nil {
			out.Payload = silencePayload
			s.write(out)
			break
		}
		fallthrough
	default:
		payloadBuf = s.tx.encode(payloadBuf[:0], samples)
		out.Payload = payloadBuf
		s.write(out)
	}
	at := s.since(time.Now())
	out.Marker = false
	out.SequenceNumber++
	out.Timestamp += s.clock / 50 // one 20 ms frame of the RTP clock

	for _, name := range t.marks {
		s.emit(&sipstage.MediaMark{EventHeader: sipstage.EventHeader{At: at}, Name: name})
	}
	for _, id := range t.played {
		s.emit(&sipstage.MediaPlayDone{EventHeader: sipstage.EventHeader{At: at}, AssetID: id})
	}
	if t.underrun {
		s.emit(&sipstage.MediaUnderrun{EventHeader: sipstage.EventHeader{At: at}})
	}
	if r := s.rec.Load(); r != nil {
		r.sent(samples)
	}
	return payloadBuf
}

// write sends one RTP packet and counts it. Pacer goroutine only.
func (s *Session) write(p *rtp.Packet) {
	if err := s.ms.WriteRTP(p); err != nil {
		if s.ctx.Err() == nil {
			s.log.DebugContext(s.ctx, "rtp write failed", "err", err)
		}
		return
	}
	s.txOctets.Add(uint64(len(p.Payload)))
	if s.txPackets.Add(1) == 1 {
		s.emit(&sipstage.MediaFirstPacket{EventHeader: sipstage.EventHeader{At: s.since(time.Now())}, Direction: "tx", Remote: s.RemoteAddr()})
	}
}

// checkTimeout emits media.timeout once per period without RTP and returns
// whether such a period is in progress.
func (s *Session) checkTimeout(now, start time.Time, timedOut bool) bool {
	last := start
	if ns := s.lastRx.Load(); ns > 0 {
		last = time.Unix(0, ns)
	}
	silence := now.Sub(last)
	if silence < s.opts.Timeout {
		return false
	}
	if !timedOut {
		s.emit(&sipstage.MediaTimeout{EventHeader: sipstage.EventHeader{At: s.since(now)}, Silence: silence})
	}
	return true
}
