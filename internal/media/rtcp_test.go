package media

import (
	"log/slog"
	"net/netip"
	"testing"
	"time"

	"github.com/pion/rtcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wnnce/sipstage/internal/engine/port"
)

// Two sessions exchange reports: each learns how its own stream arrived
// and the round-trip time.
func TestRTCPReportsBothWays(t *testing.T) {
	f, err := NewFactory(Config{BindIP: netip.MustParseAddr("127.0.0.1"), PortMin: 40000, PortMax: 40999}, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	opts := port.MediaOptions{Epoch: time.Now(), Timeout: time.Second, StatsInterval: time.Second, RTCPInterval: 100 * time.Millisecond}
	caller, err := f.NewMedia(t.Context(), opts)
	require.NoError(t, err)
	t.Cleanup(caller.Close)
	callee, err := f.NewMedia(t.Context(), opts)
	require.NoError(t, err)
	t.Cleanup(callee.Close)
	offer, err := caller.Offer()
	require.NoError(t, err)
	answer, err := callee.Answer(offer)
	require.NoError(t, err)
	require.NoError(t, caller.Accept(answer))
	caller.Start()
	callee.Start()

	// The first reports carry no LSR yet; later ones give the RTT.
	require.Eventually(t, func() bool {
		return caller.Stats().RTCPReports >= 3 && callee.Stats().RTCPReports >= 3
	}, 3*time.Second, 20*time.Millisecond)
	for _, m := range []port.Media{caller, callee} {
		st := m.Stats()
		assert.Zero(t, st.TxLost)
		assert.Zero(t, st.TxLossFraction)
		assert.Positive(t, st.RTTMs, "loopback RTT is small but measured")
		assert.Less(t, st.RTTMs, 50.0)
	}
}

// The reception report follows RFC 3550 6.4.1 across report intervals.
func TestReceptionReport(t *testing.T) {
	s := &Session{ssrc: 1, clock: 8000}
	s.remoteSSRC.Store(42)
	s.rxBase.Store(65530)
	s.rxHighest.Store(1<<16 + 9) // wrapped: 65530..65535 and 0..9 is 16 expected
	s.rxPackets.Store(12)
	var st rtcpTx
	now := time.Now()
	s.rtcp.lastSR, s.rtcp.lastSRAt = 0xabcd1234, now.Add(-500*time.Millisecond)

	rr, ok := s.receptionReport(now, &st)
	require.True(t, ok)
	assert.Equal(t, uint32(42), rr.SSRC)
	assert.Equal(t, uint32(4), rr.TotalLost)
	assert.Equal(t, uint8(4*256/16), rr.FractionLost)
	assert.Equal(t, uint32(1<<16+9), rr.LastSequenceNumber)
	assert.Equal(t, uint32(0xabcd1234), rr.LastSenderReport)
	assert.InDelta(t, 0.5*65536, float64(rr.Delay), 100)

	// Next interval: 10 more expected, all received.
	s.rxHighest.Store(1<<16 + 19)
	s.rxPackets.Store(22)
	rr, _ = s.receptionReport(now, &st)
	assert.Equal(t, uint32(4), rr.TotalLost)
	assert.Zero(t, rr.FractionLost)

	_, ok = (&Session{}).receptionReport(now, &rtcpTx{})
	assert.False(t, ok, "nothing received, nothing to report")
}

// Reports on other streams are ignored; ours give loss, jitter and RTT.
func TestNoteReports(t *testing.T) {
	s := &Session{ssrc: 7, clock: 8000}
	now := time.Now()
	sentAt := now.Add(-300 * time.Millisecond)
	s.noteReports([]rtcp.ReceptionReport{
		{SSRC: 99, TotalLost: 1000},
		{SSRC: 7, TotalLost: 3, FractionLost: 64, Jitter: 80, LastSenderReport: ntpMiddle(ntpTime(sentAt)), Delay: 65536 / 10},
	}, now)
	st := &s.rtcp
	assert.Equal(t, uint64(1), st.reports)
	assert.Equal(t, int64(3), st.lost)
	assert.InDelta(t, 0.25, st.lossFraction, 1e-9)
	assert.InDelta(t, 10.0, st.jitterMs, 1e-9, "80 ticks of an 8 kHz clock")
	assert.InDelta(t, 200.0, st.rttMs, 1, "300 ms since our SR minus 100 ms held by the remote")
}

func TestNTPTime(t *testing.T) {
	ts := time.Date(2026, 12, 5, 0, 0, 0, 500_000_000, time.UTC)
	ntp := ntpTime(ts)
	assert.Equal(t, uint64(ts.Unix()+2208988800), ntp>>32)
	assert.Equal(t, uint64(1)<<31, ntp&0xffffffff, "half a second")
}
