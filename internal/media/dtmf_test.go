package media

import (
	"encoding/binary"
	"net"
	"testing"
	"time"

	"github.com/pion/rtp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wnnce/sipstage/pkg/audio"
	"github.com/wnnce/sipstage/pkg/sipstage"
)

// A digit is its tone packets, the end packet three times, then the gap.
func TestDTMFToneSlots(t *testing.T) {
	var q txQueue
	q.pushAudio(pcmSamples(make([]byte, 100))) // 50 samples: shares no slot with the digit
	q.pushDTMF(&dtmfTone{code: 5, tone: 2, gap: 1})
	q.pushMark("after")

	slot := make([]int16, 160)
	tk := q.pop(slot)
	require.NotNil(t, tk.samples, "the audio before the digit")
	assert.False(t, tk.hasDTMF)

	var got []dtmfSlot
	var marks []string
	for range 6 {
		tk = q.pop(slot)
		require.True(t, tk.hasDTMF)
		got = append(got, tk.dtmf)
		marks = append(marks, tk.marks...)
	}
	assert.Equal(t, []dtmfSlot{
		{code: 5, first: true, tone: 1},
		{code: 5, tone: 2},
		{code: 5, end: true, report: true, tone: 2},
		{code: 5, end: true, tone: 2},
		{code: 5, end: true, tone: 2},
		{gap: true},
	}, got)
	assert.Equal(t, []string{"after"}, marks, "the mark fires once the digit is done")
	assert.False(t, q.pop(slot).hasDTMF)
}

// rtpPacket builds a packet the peer sends.
func (fx *fixture) send(t *testing.T, pkt rtp.Packet) {
	t.Helper()
	pkt.Version, pkt.SSRC = 2, 1
	raw, err := pkt.Marshal()
	require.NoError(t, err)
	_, err = fx.peer.WriteToUDP(raw, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: fx.media.ms.Laddr.Port})
	require.NoError(t, err)
	time.Sleep(5 * time.Millisecond)
}

func event(code byte, end bool, ticks uint16) []byte {
	flags := byte(10)
	if end {
		flags |= 0x80
	}
	return binary.BigEndian.AppendUint16([]byte{code, flags}, ticks)
}

func TestReceiveDTMF(t *testing.T) {
	fx := newFixture(t, sipstage.AudioPCM8k)
	fx.media.Start()
	silence := pcma().encode(nil, make([]int16, audio.FrameSamples8k))
	seq := uint16(10)
	next := func() uint16 { seq++; return seq }

	fx.send(t, rtp.Packet{Header: rtp.Header{PayloadType: 8, SequenceNumber: next(), Timestamp: 0}, Payload: silence})
	// Digit 5: three packets, the end three times.
	for i, ticks := range []uint16{160, 320, 480} {
		fx.send(t, rtp.Packet{Header: rtp.Header{PayloadType: 101, SequenceNumber: next(), Timestamp: 160, Marker: i == 0}, Payload: event(5, false, ticks)})
	}
	for range 3 {
		fx.send(t, rtp.Packet{Header: rtp.Header{PayloadType: 101, SequenceNumber: next(), Timestamp: 160}, Payload: event(5, true, 640)})
	}
	// Digit # whose end is lost, then digit D.
	fx.send(t, rtp.Packet{Header: rtp.Header{PayloadType: 101, SequenceNumber: next(), Timestamp: 1600}, Payload: event(11, false, 160)})
	fx.send(t, rtp.Packet{Header: rtp.Header{PayloadType: 101, SequenceNumber: next(), Timestamp: 3200}, Payload: event(15, true, 800)})
	fx.send(t, rtp.Packet{Header: rtp.Header{PayloadType: 13, SequenceNumber: next(), Timestamp: 4000}, Payload: []byte{40}})
	fx.send(t, rtp.Packet{Header: rtp.Header{PayloadType: 8, SequenceNumber: next(), Timestamp: 4160}, Payload: silence})
	fx.send(t, rtp.Packet{Header: rtp.Header{PayloadType: 72, SequenceNumber: 9999, Timestamp: 0}, Payload: silence}) // not the stream

	require.Eventually(t, func() bool { return len(fx.rec.find(sipstage.KindMediaDTMFRx)) == 3 }, time.Second, 5*time.Millisecond)
	var digits []string
	for _, e := range fx.rec.find(sipstage.KindMediaDTMFRx) {
		d := e.(*sipstage.MediaDTMF)
		assert.Equal(t, sipstage.DTMFRFC4733, d.Method)
		digits = append(digits, d.Digit)
	}
	assert.Equal(t, []string{"5", "#", "D"}, digits)
	assert.Equal(t, 80*time.Millisecond, fx.rec.find(sipstage.KindMediaDTMFRx)[0].(*sipstage.MediaDTMF).Duration)

	st := fx.media.Stats()
	assert.Equal(t, uint64(11), st.RxPackets, "events and comfort noise belong to the stream; PT 72 does not")
	assert.Zero(t, st.RxLost, "events take sequence numbers too")
	frames, _ := fx.rec.snapshot()
	assert.Len(t, frames, 2, "only audio is delivered")
}

func TestSendDTMF(t *testing.T) {
	fx := newFixture(t, sipstage.AudioNone)
	require.NoError(t, fx.media.SendDTMF("7", 50*time.Millisecond, 20*time.Millisecond))
	assert.ErrorIs(t, fx.media.SendDTMF("x", 50*time.Millisecond, 0), sipstage.ErrInvalidArgument)
	fx.media.Start()

	pkts := fx.receive(t, 300*time.Millisecond)
	var events []rtp.Packet
	for _, p := range pkts {
		if p.PayloadType == 101 {
			events = append(events, p)
		}
	}
	require.Len(t, events, 3+3, "three 20 ms packets for 50 ms, the end three times")
	for i, p := range events {
		assert.Equal(t, events[0].Timestamp, p.Timestamp, "one timestamp per event")
		assert.Equal(t, i == 0, p.Marker)
		assert.Equal(t, byte(7), p.Payload[0])
		assert.Equal(t, i >= 3, p.Payload[1]&0x80 != 0, "end bit")
	}
	assert.Equal(t, uint16(480), binary.BigEndian.Uint16(events[5].Payload[2:]))
	for i := 1; i < len(pkts); i++ {
		assert.Equal(t, pkts[i-1].SequenceNumber+1, pkts[i].SequenceNumber, "events and audio share the sequence")
	}

	sent := fx.rec.find(sipstage.KindMediaDTMFTx)
	require.Len(t, sent, 1)
	d := sent[0].(*sipstage.MediaDTMF)
	assert.Equal(t, "7", d.Digit)
	assert.Equal(t, 60*time.Millisecond, d.Duration)
}

func TestSendDTMFNeedsTelephoneEvent(t *testing.T) {
	s := &Session{rx: alawCodec}
	s.ctx = t.Context()
	assert.ErrorIs(t, s.SendDTMF("1", 100*time.Millisecond, 0), sipstage.ErrInvalidState)
}
