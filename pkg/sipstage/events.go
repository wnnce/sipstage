package sipstage

import (
	"time"
)

// Event is a fact reported by the platform. Concrete events are pointers to
// the structs below; consumers use a type switch.
type Event interface {
	Kind() string
	Header() *EventHeader
}

// EventHeader is common to every event.
type EventHeader struct {
	// Seq increases by one per event within a session.
	Seq uint64 `json:"seq"`
	// At is when the fact happened, on the platform clock, relative to session start.
	At time.Duration `json:"ts_ns"`
	// CallID is set for call-scoped events.
	CallID string `json:"call_id,omitempty"`
}

// Header returns h itself so embedding structs implement Event.
func (h *EventHeader) Header() *EventHeader { return h }

// Event kinds.
const (
	KindEventsGap          = "events.gap"
	KindNumberReserved     = "number.reserved"
	KindNumberReleased     = "number.released"
	KindRegistrationActive = "registration.active"
	KindRegistrationFailed = "registration.failed"
	KindRegistrationEnded  = "registration.ended"
	KindCallIncoming       = "call.incoming"
	KindCallDialing        = "call.dialing"
	KindCallProgress       = "call.progress"
	KindCallEarlyMedia     = "call.early_media"
	KindCallAnswered       = "call.answered"
	KindCallReoffer        = "call.reoffer"
	KindCallRefer          = "call.refer"
	KindCallRequest        = "call.request"
	KindCallEnded          = "call.ended"
	KindSIPRx              = "sip.rx"
	KindSIPTx              = "sip.tx"
	KindMediaFirstRx       = "media.first_rx"
	KindMediaFirstTx       = "media.first_tx"
	KindMediaMark          = "media.mark"
	KindMediaSpeechStart   = "media.speech_start"
	KindMediaSpeechStop    = "media.speech_stop"
	KindMediaStats         = "media.stats"
	KindMediaUnderrun      = "media.underrun"
	KindMediaTimeout       = "media.timeout"
	KindMediaPlayDone      = "media.play_done"
	KindMediaDTMFRx        = "media.dtmf_rx"
	KindMediaDTMFTx        = "media.dtmf_tx"
	KindRecordingReady     = "recording.ready"
)

// EventsGap tells a subscriber that events From..To were dropped because it
// fell behind. The full log is available through the REST API.
type EventsGap struct {
	EventHeader
	From uint64 `json:"from"`
	To   uint64 `json:"to"`
}

// NumberReserved reports a new reservation.
type NumberReserved struct {
	EventHeader
	Reservation
}

// Release reasons.
const (
	ReleaseRequested = "requested"
	ReleaseExpired   = "expired"
	ReleaseClosed    = "session_closed"
	ReleaseExhausted = "max_calls"
)

// NumberReleased reports that a number no longer routes to the session.
type NumberReleased struct {
	EventHeader
	Number string `json:"number"`
	Reason string `json:"reason"`
}

// RegistrationActive reports a successful initial registration or renewal.
type RegistrationActive struct {
	EventHeader
	Registration
}

// RegistrationFailed reports a failed background registration renewal.
type RegistrationFailed struct {
	EventHeader
	ID     string `json:"id"`
	AOR    string `json:"aor"`
	Code   int    `json:"code,omitempty"`
	Reason string `json:"reason,omitempty"`
	Error  string `json:"error,omitempty"`
}

// RegistrationEnded reports that a registration was removed.
type RegistrationEnded struct {
	EventHeader
	ID     string `json:"id"`
	AOR    string `json:"aor"`
	Reason string `json:"reason"`
}

// CallIncoming reports an INVITE to a reserved number.
type CallIncoming struct {
	EventHeader
	CallInfo
}

// CallDialing reports that an outbound INVITE was sent.
type CallDialing struct {
	EventHeader
	CallInfo
}

// CallProgress reports a provisional response (1xx) to an outbound INVITE.
type CallProgress struct {
	EventHeader
	Code   int    `json:"code"`
	Reason string `json:"reason"`
}

// MediaInfo describes the negotiated media of a call.
type MediaInfo struct {
	Codec       string `json:"codec"`
	LocalMedia  string `json:"local_media"`
	RemoteMedia string `json:"remote_media"`
	// SRTP reports whether media is encrypted (SDES-SRTP, RTP/SAVP).
	SRTP bool `json:"srtp"`
}

// CallEarlyMedia reports that media flows before the answer: an outbound
// call got a provisional response with SDP (usually 183), or an inbound
// call was given early media. call.answered follows if the call is
// answered; its SDP must keep the media as it is.
type CallEarlyMedia struct {
	EventHeader
	MediaInfo
}

// CallAnswered reports that the call is established and media flows.
type CallAnswered struct {
	EventHeader
	MediaInfo
}

// CallReoffer reports an SDP offer received inside an established call: a
// re-INVITE or an UPDATE, such as a session refresh or hold/unhold. Offers
// that keep the negotiated codec, address, profile and SRTP key are accepted;
// others are refused with 488 and the call continues unchanged.
type CallReoffer struct {
	EventHeader
	// Method is INVITE or UPDATE.
	Method   string `json:"method"`
	Accepted bool   `json:"accepted"`
	// Direction is the offered media direction (sendrecv, sendonly, recvonly, inactive).
	Direction string `json:"direction,omitempty"`
	// Reason says why an offer was refused.
	Reason string `json:"reason,omitempty"`
}

// CallRefer reports an inbound in-dialog REFER request.
type CallRefer struct {
	EventHeader
	ReferTo string              `json:"refer_to"`
	Headers map[string][]string `json:"headers,omitempty"`
}

// CallRequest reports an inbound in-dialog SIP request awaiting Call.Respond.
type CallRequest struct {
	EventHeader
	RequestID   string              `json:"request_id"`
	Method      string              `json:"method"`
	Headers     map[string][]string `json:"headers,omitempty"`
	ContentType string              `json:"content_type,omitempty"`
	Body        string              `json:"body,omitempty"`
}

// End causes.
const (
	CauseLocalHangup   = "local_hangup"
	CauseRemoteHangup  = "remote_hangup"
	CauseRemoteCancel  = "remote_cancel"
	CauseRejected      = "rejected"
	CauseNoAnswer      = "no_answer"
	CauseUnattended    = "unattended"
	CauseSessionClosed = "session_closed"
	CauseShutdown      = "shutdown"
	CauseMaxDuration   = "max_duration"
	CauseError         = "error"
)

// CallEnded reports the end of a call.
type CallEnded struct {
	EventHeader
	// Cause is one of the Cause* constants.
	Cause string `json:"cause"`
	// Code is the final SIP status of a call that was never answered: the
	// response sent for inbound calls, the one received for outbound calls.
	Code int `json:"code,omitempty"`
	// Reason is the reason phrase of that response.
	Reason string `json:"reason,omitempty"`
	// Duration is the answered time, zero if never answered.
	Duration time.Duration `json:"duration_ns"`
	Stats    RTPStats      `json:"stats"`
}

// SIPMessage carries a raw SIP message (sip.rx or sip.tx).
type SIPMessage struct {
	EventHeader
	// Direction is "rx" or "tx".
	Direction string `json:"direction"`
	Transport string `json:"transport"`
	Remote    string `json:"remote"`
	Message   string `json:"message"`
}

// MediaFirstPacket reports the first RTP packet in one direction.
type MediaFirstPacket struct {
	EventHeader
	// Direction is "rx" or "tx".
	Direction string `json:"direction"`
	Remote    string `json:"remote,omitempty"`
}

// MediaMark reports that playback reached a marker. At is the send time.
type MediaMark struct {
	EventHeader
	Name string `json:"name"`
}

// MediaSpeech reports a speech edge on the downlink. At is the edge time.
type MediaSpeech struct {
	EventHeader
	Start     bool    `json:"start"`
	LevelDBFS float64 `json:"level_dbfs"`
}

// RTPStats summarises media in both directions.
type RTPStats struct {
	RxPackets    uint64  `json:"rx_packets"`
	RxLost       uint64  `json:"rx_lost"`
	RxReordered  uint64  `json:"rx_reordered"`
	RxDuplicates uint64  `json:"rx_duplicates"`
	RxJitterMs   float64 `json:"rx_jitter_ms"`
	TxPackets    uint64  `json:"tx_packets"`
	// TxFilled counts frames sent as silence because no audio was queued.
	TxFilled uint64 `json:"tx_filled"`
	// Dropped counts downlink frames dropped because the consumer was slow.
	Dropped uint64 `json:"dropped"`

	// The remote's view of our stream, from its RTCP reception reports.
	// RTCPReports counts the reports; while it is zero the rest is unknown.
	RTCPReports uint64 `json:"rtcp_reports"`
	// TxLost is the cumulative loss the remote reported (RFC 3550: expected
	// minus received, so duplicates can offset losses).
	TxLost int64 `json:"tx_lost"`
	// TxLossFraction is the share of packets lost in the remote's last
	// report interval, 0 to 1.
	TxLossFraction float64 `json:"tx_loss_fraction"`
	TxJitterMs     float64 `json:"tx_jitter_ms"`
	// RTTMs is the round-trip time from the last report that referred to
	// one of our sender reports.
	RTTMs float64 `json:"rtt_ms"`
}

// MediaStats is emitted periodically while media flows.
type MediaStats struct {
	EventHeader
	RTPStats
}

// MediaDTMF reports a DTMF digit received (media.dtmf_rx) or sent
// (media.dtmf_tx). At is when the digit started: the arrival of its first
// packet or of its INFO, or the sending of either. Received digits are
// reported once they end.
type MediaDTMF struct {
	EventHeader
	// Direction is "rx" or "tx".
	Direction string        `json:"direction"`
	Digit     string        `json:"digit"`
	Duration  time.Duration `json:"duration_ns"`
	// Method is DTMFRFC4733 or DTMFInfo.
	Method string `json:"method"`
	// Error says why a digit sent by INFO was refused.
	Error string `json:"error,omitempty"`
}

// MediaUnderrun reports that the uplink queue ran empty; silence follows.
type MediaUnderrun struct {
	EventHeader
}

// MediaTimeout reports that no RTP arrived for Silence.
type MediaTimeout struct {
	EventHeader
	Silence time.Duration `json:"silence_ns"`
}

// MediaPlayDone reports that an asset finished playing.
type MediaPlayDone struct {
	EventHeader
	AssetID string `json:"asset_id"`
}

// RecordingReady reports a finished recording.
type RecordingReady struct {
	EventHeader
	RecordingID string        `json:"recording_id"`
	Duration    time.Duration `json:"duration_ns"`
}

// Kind implements Event.
func (*EventsGap) Kind() string { return KindEventsGap }

// Kind implements Event.
func (*NumberReserved) Kind() string { return KindNumberReserved }

// Kind implements Event.
func (*NumberReleased) Kind() string { return KindNumberReleased }

// Kind implements Event.
func (*RegistrationActive) Kind() string { return KindRegistrationActive }

// Kind implements Event.
func (*RegistrationFailed) Kind() string { return KindRegistrationFailed }

// Kind implements Event.
func (*RegistrationEnded) Kind() string { return KindRegistrationEnded }

// Kind implements Event.
func (*CallIncoming) Kind() string { return KindCallIncoming }

// Kind implements Event.
func (*CallDialing) Kind() string { return KindCallDialing }

// Kind implements Event.
func (*CallProgress) Kind() string { return KindCallProgress }

// Kind implements Event.
func (*CallEarlyMedia) Kind() string { return KindCallEarlyMedia }

// Kind implements Event.
func (*CallAnswered) Kind() string { return KindCallAnswered }

// Kind implements Event.
func (*CallEnded) Kind() string { return KindCallEnded }

// Kind implements Event.
func (*CallReoffer) Kind() string { return KindCallReoffer }

// Kind implements Event.
func (*CallRefer) Kind() string { return KindCallRefer }

// Kind implements Event.
func (*CallRequest) Kind() string { return KindCallRequest }

// Kind implements Event.
func (*MediaMark) Kind() string { return KindMediaMark }

// Kind implements Event.
func (*MediaStats) Kind() string { return KindMediaStats }

// Kind implements Event.
func (*MediaUnderrun) Kind() string { return KindMediaUnderrun }

// Kind implements Event.
func (*MediaTimeout) Kind() string { return KindMediaTimeout }

// Kind implements Event.
func (*MediaPlayDone) Kind() string { return KindMediaPlayDone }

// Kind implements Event.
func (*RecordingReady) Kind() string { return KindRecordingReady }

// Kind returns sip.rx or sip.tx.
func (e *SIPMessage) Kind() string {
	if e.Direction == "tx" {
		return KindSIPTx
	}
	return KindSIPRx
}

// Kind returns media.first_rx or media.first_tx.
func (e *MediaFirstPacket) Kind() string {
	if e.Direction == "tx" {
		return KindMediaFirstTx
	}
	return KindMediaFirstRx
}

// Kind returns media.dtmf_rx or media.dtmf_tx.
func (e *MediaDTMF) Kind() string {
	if e.Direction == "tx" {
		return KindMediaDTMFTx
	}
	return KindMediaDTMFRx
}

// Kind returns media.speech_start or media.speech_stop.
func (e *MediaSpeech) Kind() string {
	if e.Start {
		return KindMediaSpeechStart
	}
	return KindMediaSpeechStop
}

// NewEvent returns an empty event for kind, for decoders.
func NewEvent(kind string) (Event, bool) {
	switch kind {
	case KindEventsGap:
		return &EventsGap{}, true
	case KindNumberReserved:
		return &NumberReserved{}, true
	case KindNumberReleased:
		return &NumberReleased{}, true
	case KindRegistrationActive:
		return &RegistrationActive{}, true
	case KindRegistrationFailed:
		return &RegistrationFailed{}, true
	case KindRegistrationEnded:
		return &RegistrationEnded{}, true
	case KindCallIncoming:
		return &CallIncoming{}, true
	case KindCallDialing:
		return &CallDialing{}, true
	case KindCallProgress:
		return &CallProgress{}, true
	case KindCallEarlyMedia:
		return &CallEarlyMedia{}, true
	case KindCallAnswered:
		return &CallAnswered{}, true
	case KindCallEnded:
		return &CallEnded{}, true
	case KindCallReoffer:
		return &CallReoffer{}, true
	case KindCallRefer:
		return &CallRefer{}, true
	case KindCallRequest:
		return &CallRequest{}, true
	case KindSIPRx:
		return &SIPMessage{Direction: "rx"}, true
	case KindSIPTx:
		return &SIPMessage{Direction: "tx"}, true
	case KindMediaFirstRx:
		return &MediaFirstPacket{Direction: "rx"}, true
	case KindMediaFirstTx:
		return &MediaFirstPacket{Direction: "tx"}, true
	case KindMediaMark:
		return &MediaMark{}, true
	case KindMediaSpeechStart:
		return &MediaSpeech{Start: true}, true
	case KindMediaSpeechStop:
		return &MediaSpeech{}, true
	case KindMediaStats:
		return &MediaStats{}, true
	case KindMediaUnderrun:
		return &MediaUnderrun{}, true
	case KindMediaTimeout:
		return &MediaTimeout{}, true
	case KindMediaPlayDone:
		return &MediaPlayDone{}, true
	case KindRecordingReady:
		return &RecordingReady{}, true
	case KindMediaDTMFRx:
		return &MediaDTMF{Direction: "rx"}, true
	case KindMediaDTMFTx:
		return &MediaDTMF{Direction: "tx"}, true
	}
	return nil, false
}
