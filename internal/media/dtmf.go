package media

import (
	"encoding/binary"
	"fmt"
	"strings"
	"time"

	"github.com/emiago/diago/media"
	"github.com/pion/rtp"

	"github.com/wnnce/sipstage/internal/engine/port"
	"github.com/wnnce/sipstage/pkg/audio"
	"github.com/wnnce/sipstage/pkg/sipstage"
)

// payloadCN is the static payload type of comfort noise (RFC 3389). It is
// counted as part of the stream but not decoded.
const payloadCN = 13

// dtmfEndPackets is how often the last packet of an event is sent (RFC 4733 2.5.1.4).
const dtmfEndPackets = 3

// dtmfVolume is the power level of sent events, in -dBm0 (RFC 4733 2.3.4).
const dtmfVolume = 10

// dtmfRx follows the event being received. Receive goroutine only.
type dtmfRx struct {
	active bool
	ended  bool
	ts     uint32 // RTP timestamp: one per event, repeated in its packets
	digit  rune
	at     time.Duration
	ticks  uint16 // duration so far, in RTP clock ticks
}

// receiveDTMF handles a telephone-event packet. An event is reported when
// its end arrives, or when the next one starts if its end was lost.
func (s *Session) receiveDTMF(rx *rxState, pkt *rtp.Packet, at time.Duration) {
	var ev media.DTMFEvent
	if media.DTMFDecode(pkt.Payload, &ev) != nil || int(ev.Event) >= len(sipstage.DTMFDigits) {
		return // short, or an event that is not a digit (e.g. flash)
	}
	d := &rx.dtmf
	if !d.active || pkt.Timestamp != d.ts {
		if d.active && !d.ended {
			s.emitDTMFRx(d)
		}
		*d = dtmfRx{active: true, ts: pkt.Timestamp, digit: rune(sipstage.DTMFDigits[ev.Event]), at: at}
	}
	if d.ended {
		return // a repeated end packet
	}
	d.ticks = max(d.ticks, ev.Duration)
	if ev.EndOfEvent {
		d.ended = true
		s.emitDTMFRx(d)
	}
}

func (s *Session) emitDTMFRx(d *dtmfRx) {
	s.emit(&sipstage.MediaDTMF{
		EventHeader: sipstage.EventHeader{At: d.at},
		Direction:   "rx",
		Digit:       string(d.digit),
		Duration:    time.Duration(d.ticks) * time.Second / time.Duration(s.dtmfClock),
		Method:      sipstage.DTMFRFC4733,
	})
}

// dtmfTone is a digit waiting in the uplink queue. The pacer sends it as
// tone packets, end packets and then silence for the gap, one per slot.
type dtmfTone struct {
	code  uint8
	tone  int // slots of tone
	gap   int // slots of silence after the end packets
	slots int // slots taken so far
}

// dtmfSlot is what the pacer sends in a slot of a digit.
type dtmfSlot struct {
	code   uint8
	first  bool // the first packet: marker bit, new event timestamp
	end    bool
	report bool   // the first end packet: the digit is reported
	tone   uint16 // event duration so far, in slots
	gap    bool   // silence after the digit, not an event packet
}

// next returns the slot to send and whether the digit is finished.
func (t *dtmfTone) next() (dtmfSlot, bool) {
	i := t.slots
	t.slots++
	switch {
	case i < t.tone:
		return dtmfSlot{code: t.code, first: i == 0, tone: uint16(i + 1)}, false //nolint:gosec // G115: at most 100 slots
	case i < t.tone+dtmfEndPackets:
		return dtmfSlot{code: t.code, end: true, report: i == t.tone, tone: uint16(t.tone)}, t.slots == t.tone+dtmfEndPackets+t.gap //nolint:gosec // G115: at most 100 slots
	default:
		return dtmfSlot{gap: true}, t.slots == t.tone+dtmfEndPackets+t.gap
	}
}

// SendDTMF implements port.Media.
func (s *Session) SendDTMF(digits string, duration, gap time.Duration) error {
	if s.ctx.Err() != nil {
		return sipstage.ErrCallEnded
	}
	if !s.negotiated() || !s.dtmf {
		return fmt.Errorf("media: telephone-event was not negotiated: %w", sipstage.ErrInvalidState)
	}
	frames := func(d time.Duration) int { return int((d + audio.FrameDuration - 1) / audio.FrameDuration) }
	for _, r := range digits {
		code := strings.IndexRune(sipstage.DTMFDigits, r)
		if code < 0 {
			return fmt.Errorf("media: DTMF digit %q: %w", r, sipstage.ErrInvalidArgument)
		}
		s.queue.pushDTMF(&dtmfTone{code: uint8(code), tone: max(1, frames(duration)), gap: frames(gap)}) //nolint:gosec // G115: below 16
	}
	return nil
}

// sendDTMF sends the event packet of a slot. Pacer goroutine only; out
// carries the sequence number and the timestamp the slot would have had.
func (s *Session) sendDTMF(out *rtp.Packet, d dtmfSlot, st *dtmfTx) {
	if d.first {
		st.ts, st.at = out.Timestamp, s.since(time.Now())
	}
	ev := rtp.Packet{Header: out.Header, Payload: st.payload[:0]}
	ev.PayloadType, ev.Timestamp, ev.Marker = s.dtmfTxPT, st.ts, d.first
	ticks := d.tone * uint16(s.dtmfClock/50) //nolint:gosec // G115: at most 100 slots of 160 ticks
	flags := byte(dtmfVolume)
	if d.end {
		flags |= 0x80
	}
	ev.Payload = append(ev.Payload, d.code, flags)
	ev.Payload = binary.BigEndian.AppendUint16(ev.Payload, ticks)
	if err := s.ms.WriteRTP(&ev); err != nil {
		if s.ctx.Err() == nil {
			s.log.DebugContext(s.ctx, "rtp write failed", "err", err)
		}
		return
	}
	s.txPackets.Add(1)
	s.txOctets.Add(uint64(len(ev.Payload)))
	if d.report {
		s.emit(&sipstage.MediaDTMF{
			EventHeader: sipstage.EventHeader{At: st.at},
			Direction:   "tx",
			Digit:       string(sipstage.DTMFDigits[d.code]),
			Duration:    time.Duration(ticks) * time.Second / time.Duration(s.dtmfClock),
			Method:      sipstage.DTMFRFC4733,
		})
	}
}

// dtmfTx is the pacer's state for the digit being sent.
type dtmfTx struct {
	ts      uint32
	at      time.Duration
	payload [4]byte
}

// useNegotiatedDTMF finds telephone-event among the negotiated codecs.
func (s *Session) useNegotiatedDTMF() {
	for _, c := range s.ms.CommonCodecs() {
		if strings.EqualFold(c.Name, media.CodecTelephoneEvent8000.Name) {
			s.dtmf, s.dtmfRxPT, s.dtmfTxPT, s.dtmfClock = true, c.PayloadTypeRecv(), c.PayloadType, c.SampleRate
			return
		}
	}
}

var _ port.Media = (*Session)(nil)
