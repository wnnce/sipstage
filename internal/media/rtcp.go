package media

import (
	"errors"
	"math"
	"net"
	"sync"
	"time"

	"github.com/pion/rtcp"
)

// defaultRTCPInterval is how often a report is sent unless configured
// (RFC 3550 6.2 suggests 5 s for a two-party session); the first goes out
// after half of it.
const defaultRTCPInterval = 5 * time.Second

// rtcpState is what the RTCP reader learns for the reports we send and
// for Stats. The reader writes it, the pacer and Stats read it.
type rtcpState struct {
	mu sync.Mutex
	// The last sender report from the remote: the middle 32 bits of its
	// NTP time and when it arrived, for LSR and DLSR.
	lastSR   uint32
	lastSRAt time.Time
	// The remote's last report on our stream.
	reports      uint64
	lost         int64
	lossFraction float64
	jitterMs     float64
	rttMs        float64
}

// rtcpTx is the pacer's state between two reports.
type rtcpTx struct {
	next     time.Time
	expected uint64
	received uint64
}

// ntpTime converts t to a 64-bit NTP timestamp (seconds since 1900, 32.32).
func ntpTime(t time.Time) uint64 {
	const ntpEpochOffset = 2208988800                    // 1900-01-01 to 1970-01-01, in seconds
	secs := uint64(t.Unix() + ntpEpochOffset)            //nolint:gosec // G115: after 1970
	frac := uint64(t.Nanosecond()) << 32 / 1_000_000_000 //nolint:gosec // G115: below one second
	return secs<<32 | frac
}

// ntpMiddle is the middle 32 bits of an NTP timestamp, as LSR carries it.
func ntpMiddle(ntp uint64) uint32 { return uint32(ntp >> 16) } //nolint:gosec // G115: truncation intended

// sendReport sends a sender report, with a reception report on the remote's
// stream once there is one, and our CNAME. Pacer goroutine only.
func (s *Session) sendReport(now time.Time, rtpTime uint32, st *rtcpTx) {
	sr := &rtcp.SenderReport{
		SSRC:        s.ssrc,
		NTPTime:     ntpTime(now),
		RTPTime:     rtpTime,
		PacketCount: uint32(s.txPackets.Load()), //nolint:gosec // G115: wraps as RFC 3550 says
		OctetCount:  uint32(s.txOctets.Load()),  //nolint:gosec // G115: wraps as RFC 3550 says
	}
	if rr, ok := s.receptionReport(now, st); ok {
		sr.Reports = []rtcp.ReceptionReport{rr}
	}
	sdes := &rtcp.SourceDescription{Chunks: []rtcp.SourceDescriptionChunk{{
		Source: s.ssrc,
		Items:  []rtcp.SourceDescriptionItem{{Type: rtcp.SDESCNAME, Text: s.cname}},
	}}}
	if err := s.ms.WriteRTCP(&rtcp.CompoundPacket{sr, sdes}); err != nil && s.ctx.Err() == nil {
		s.log.DebugContext(s.ctx, "rtcp write failed", "err", err)
	}
}

// receptionReport describes the remote's stream as RFC 3550 6.4.1 asks.
func (s *Session) receptionReport(now time.Time, st *rtcpTx) (rtcp.ReceptionReport, bool) {
	received := s.rxPackets.Load()
	if received == 0 {
		return rtcp.ReceptionReport{}, false
	}
	highest := s.rxHighest.Load()
	expected := uint64(highest-s.rxBase.Load()) + 1

	lost := max(0, min(0x7fffff, int64(expected)-int64(received))) //nolint:gosec // G115: packet counts
	var fraction uint8
	if expInterval := expected - st.expected; expInterval > 0 {
		if lostInterval := int64(expInterval) - int64(received-st.received); lostInterval > 0 { //nolint:gosec // G115: packet counts
			fraction = uint8(min(255, lostInterval<<8/int64(expInterval))) //nolint:gosec // G115: clamped
		}
	}
	st.expected, st.received = expected, received

	rr := rtcp.ReceptionReport{
		SSRC:               s.remoteSSRC.Load(),
		FractionLost:       fraction,
		TotalLost:          uint32(lost), // clamped to 24 bits above
		LastSequenceNumber: highest,
		Jitter:             uint32(math.Float64frombits(s.rxJitterBits.Load()) * float64(s.clock) / 1000),
	}
	s.rtcp.mu.Lock()
	if !s.rtcp.lastSRAt.IsZero() {
		rr.LastSenderReport = s.rtcp.lastSR
		rr.Delay = uint32(now.Sub(s.rtcp.lastSRAt).Seconds() * 65536)
	}
	s.rtcp.mu.Unlock()
	return rr, true
}

// rtcpLoop reads RTCP until the sockets are closed.
func (s *Session) rtcpLoop() {
	buf := make([]byte, 1500)
	pkts := make([]rtcp.Packet, 16)
	for {
		n, err := s.ms.ReadRTCP(buf, pkts)
		now := time.Now()
		if err != nil {
			if s.ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			s.log.DebugContext(s.ctx, "rtcp read failed", "err", err)
			continue
		}
		for _, p := range pkts[:n] {
			switch r := p.(type) {
			case *rtcp.SenderReport:
				s.rtcp.mu.Lock()
				s.rtcp.lastSR, s.rtcp.lastSRAt = ntpMiddle(r.NTPTime), now
				s.rtcp.mu.Unlock()
				s.noteReports(r.Reports, now)
			case *rtcp.ReceiverReport:
				s.noteReports(r.Reports, now)
			}
		}
	}
}

// noteReports keeps the remote's report on our stream, if there is one.
func (s *Session) noteReports(reports []rtcp.ReceptionReport, now time.Time) {
	for _, r := range reports {
		if r.SSRC != s.ssrc {
			continue
		}
		s.rtcp.mu.Lock()
		s.rtcp.reports++
		s.rtcp.lost = int64(r.TotalLost)
		s.rtcp.lossFraction = float64(r.FractionLost) / 256
		s.rtcp.jitterMs = float64(r.Jitter) / float64(s.clock) * 1000
		if r.LastSenderReport != 0 {
			// RTT = arrival - LSR - DLSR in 1/65536 s (RFC 3550 6.4.1),
			// computed modulo 2^32 like the fields; a "negative" result
			// (clock trouble) is ignored.
			if rtt := ntpMiddle(ntpTime(now)) - r.LastSenderReport - r.Delay; rtt < 1<<31 {
				s.rtcp.rttMs = float64(rtt) / 65536 * 1000
			}
		}
		s.rtcp.mu.Unlock()
	}
}
