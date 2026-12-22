// Package sipstage is the public API of the sipstage platform: a programmable
// SIP endpoint. It contains only interfaces and types.
//
// Two implementations exist: pkg/sipstage/local runs the platform in-process,
// and pkg/client talks to a remote platform over WebSocket. Business programs
// (probes, simulated users) depend only on this package and can switch between
// the two without code changes.
package sipstage

import (
	"cmp"
	"context"
	"fmt"
	"iter"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/wnnce/sipstage/pkg/audio"
)

// Platform opens sessions.
type Platform interface {
	Open(ctx context.Context, opts SessionOptions) (Session, error)
}

// SessionOptions configures a session. The zero value is usable.
type SessionOptions struct {
	// Labels are free-form metadata echoed in logs and history.
	Labels map[string]string `json:"labels,omitempty"`
	// Audio is the downlink format. Empty means AudioPCM8k.
	Audio AudioFormat `json:"audio,omitempty"`
	// Codecs is the codec preference, most preferred first. Outbound calls
	// offer them in this order; inbound calls answer with the first one the
	// offer contains. Empty means DefaultCodecs.
	Codecs []string `json:"codecs,omitempty"`
	// SIPTrace enables sip.rx / sip.tx events carrying raw messages.
	SIPTrace bool `json:"sip_trace,omitempty"`
	// Unattended rejects incoming calls nobody acted on. Zero disables it.
	Unattended UnattendedPolicy `json:"unattended"`
	// MediaTimeout reports media.timeout after this long without RTP.
	// Zero uses the platform default.
	MediaTimeout time.Duration `json:"media_timeout,omitempty"`
	// DetachTimeout keeps a remote session alive this long after its
	// connection drops so the consumer can resume. Zero closes it at once.
	// It has no effect in-process.
	DetachTimeout time.Duration `json:"detach_timeout,omitempty"`
}

// UnattendedPolicy rejects an incoming call with Code if no Ring, Answer or
// Reject arrives within After.
type UnattendedPolicy struct {
	After time.Duration `json:"after,omitempty"`
	Code  int           `json:"code,omitempty"`
}

// Session is one use of the platform. Remote sessions map to one WebSocket.
type Session interface {
	// ID identifies the session, also for resuming a remote session.
	ID() string
	// Reserve binds a number to this session. An empty Number picks a random one.
	Reserve(ctx context.Context, req ReserveRequest) (Reservation, error)
	// Release frees a number held by this session.
	Release(ctx context.Context, number string) error
	// Register binds an external SIP registrar account to this session and
	// keeps the registration renewed until Unregister or session close.
	// Inbound INVITEs addressed to the registered contact route to this session.
	Register(ctx context.Context, req RegisterRequest) (Registration, error)
	// Unregister sends a deregistration (Expires: 0) and removes a registration.
	Unregister(ctx context.Context, id string) error
	// Events yields events with a sequence number above afterSeq, in order.
	// The sequence ends when ctx is done or the session is closed.
	Events(ctx context.Context, afterSeq uint64) iter.Seq[Event]
	// Dial places an outbound call. It returns once the INVITE is sent;
	// call.progress, call.answered or call.ended follow.
	Dial(ctx context.Context, req DialRequest) (Call, error)
	// Call returns a call of this session by ID.
	Call(id string) (Call, bool)
	// Close ends the session, its calls and its reservations.
	Close() error
	// Done is closed when the session has ended.
	Done() <-chan struct{}
}

// ReserveRequest asks for a number.
type ReserveRequest struct {
	// Number requests a specific number. It must be in the caller's allowed ranges.
	Number string `json:"number,omitempty"`
	// TTL bounds the reservation; zero uses the platform default.
	TTL time.Duration `json:"ttl,omitempty"`
	// MaxCalls limits how many INVITEs the number accepts; zero means unlimited.
	MaxCalls int `json:"max_calls,omitempty"`
	// Labels are echoed in events and history.
	Labels map[string]string `json:"labels,omitempty"`
}

// Reservation is a number bound to a session.
type Reservation struct {
	Number    string            `json:"number"`
	ExpiresAt time.Time         `json:"expires_at"`
	MaxCalls  int               `json:"max_calls,omitempty"`
	Labels    map[string]string `json:"labels,omitempty"`
}

// RegisterRequest registers a SIP Address-of-Record (AOR) with a registrar.
type RegisterRequest struct {
	// AOR is the SIP Address-of-Record to register, e.g. "sip:1001@pbx.example.com".
	// Used for To and From headers; also identifies the registrar when Registrar is empty.
	AOR string `json:"aor"`
	// Registrar is an optional registrar SIP URI (e.g. "sip:pbx.example.com:5060;transport=tcp").
	// Defaults to the scheme and host of AOR.
	Registrar string `json:"registrar,omitempty"`
	// Proxy is an optional outbound proxy SIP URI (loose-routed via Route header).
	// When set, Proxy selects the transport and is checked against dial_targets.
	Proxy string `json:"proxy,omitempty"`
	// Username and Password answer 401/407 Digest challenges. Username defaults to AOR's user.
	Username string `json:"username,omitempty"`
	Password string `json:"password,omitempty"`
	// Expires is the requested registration lifetime (default 60s).
	Expires time.Duration `json:"expires,omitempty"`
	// Headers are added to each REGISTER request.
	Headers []Header `json:"headers,omitempty"`
}

// Registration describes an active SIP registration held by a session.
type Registration struct {
	ID          string        `json:"id"`
	AOR         string        `json:"aor"`
	Registrar   string        `json:"registrar"`
	ContactUser string        `json:"contact_user"`
	Transport   string        `json:"transport"`
	Expires     time.Duration `json:"expires"`
	ExpiresAt   time.Time     `json:"expires_at"`
}

// DialRequest describes an outbound call.
type DialRequest struct {
	// Target is the SIP URI to call, e.g. "sip:echo-test@198.51.100.187:5060".
	// Add ";transport=tcp" or ";transport=tls" (or use "sips:") to call over
	// TCP or TLS; the platform must listen on that transport. The host (or
	// Proxy's host, when Proxy is set) must be in the caller's dial targets.
	Target string `json:"target"`
	// Proxy is an optional outbound proxy SIP URI (e.g.
	// "sip:198.51.100.10:5060;transport=tcp"). When set, the INVITE is sent
	// to the proxy with a loose-routing Route header while Request-URI keeps
	// Target. Proxy selects the SIP transport and is checked against
	// dial_targets.
	Proxy string `json:"proxy,omitempty"`
	// From is the user part, "user@domain", or full SIP URI of the From
	// header. Defaults to "sipstage" at the transport's public address.
	From string `json:"from,omitempty"`
	// DisplayName is the From display name.
	DisplayName string `json:"display_name,omitempty"`
	// Headers are added to the INVITE.
	Headers []Header `json:"headers,omitempty"`
	// Timeout cancels the call if it is not answered in time. Zero means 60s.
	Timeout time.Duration `json:"timeout,omitempty"`
	// Username and Password answer a Digest challenge (401/407), if any.
	Username string `json:"username,omitempty"`
	Password string `json:"password,omitempty"`
	// SRTP overrides the SRTP mode configured for the target's transport.
	SRTP SRTPMode `json:"srtp,omitempty"`
}

// SRTPMode is the SDES-SRTP policy for the media of a call.
type SRTPMode string

// SRTP modes. Calls whose SDP does not fit the mode are refused: an
// inbound call with 488, an outbound answer by hanging up.
const (
	// SRTPDefault uses the mode configured for the call's SIP transport.
	SRTPDefault SRTPMode = ""
	// SRTPOff allows plain RTP (RTP/AVP) only.
	SRTPOff SRTPMode = "off"
	// SRTPOptional answers SRTP or plain RTP as offered, and offers plain RTP.
	SRTPOptional SRTPMode = "optional"
	// SRTPRequired allows SRTP (RTP/SAVP) only, and offers it.
	SRTPRequired SRTPMode = "required"
)

// Valid reports whether m is one of the modes, including SRTPDefault.
func (m SRTPMode) Valid() bool {
	switch m {
	case SRTPDefault, SRTPOff, SRTPOptional, SRTPRequired:
		return true
	}
	return false
}

// SIP transports, as in CallInfo.Transport and the ";transport=" URI parameter.
const (
	TransportUDP = "udp"
	TransportTCP = "tcp"
	TransportTLS = "tls"
)

// Codecs, as in SessionOptions.Codecs and CallAnswered.Codec.
const (
	CodecPCMA = "PCMA"
	CodecPCMU = "PCMU"
	// CodecG722 is wideband: 16 kHz audio.
	CodecG722 = "G722"
)

// DefaultCodecs is the preference of a session that sets none.
func DefaultCodecs() []string { return []string{CodecPCMA, CodecPCMU} }

// NormalizeCodecs checks a codec preference and returns it in canonical
// spelling, or DefaultCodecs if it is empty. Pass-through downlink
// (AudioG711) allows G.711 only.
func NormalizeCodecs(codecs []string, downlink AudioFormat) ([]string, error) {
	if len(codecs) == 0 {
		return DefaultCodecs(), nil
	}
	out := make([]string, 0, len(codecs))
	for _, c := range codecs {
		name := strings.ToUpper(c)
		switch {
		case name != CodecPCMA && name != CodecPCMU && name != CodecG722:
			return nil, fmt.Errorf("sipstage: unknown codec %q (known: %s, %s, %s)", c, CodecPCMA, CodecPCMU, CodecG722)
		case slices.Contains(out, name):
			return nil, fmt.Errorf("sipstage: codec %s listed twice", name)
		case downlink == AudioG711 && name == CodecG722:
			return nil, fmt.Errorf("sipstage: codec %s cannot be passed through as g711 audio", name)
		}
		out = append(out, name)
	}
	return out, nil
}

// Call directions.
const (
	DirectionInbound  = "inbound"
	DirectionOutbound = "outbound"
)

// Header is a SIP header to add to a message.
type Header struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// CallState is the lifecycle state of a call.
type CallState string

// Call states. Inbound calls start incoming, outbound calls start dialing.
const (
	StateDialing  CallState = "dialing"
	StateIncoming CallState = "incoming"
	StateRinging  CallState = "ringing"
	// StateEarly is a call not answered yet whose media already flows
	// (early media, 183 Session Progress with SDP).
	StateEarly    CallState = "early"
	StateAnswered CallState = "answered"
	StateEnded    CallState = "ended"
)

// CallInfo describes the INVITE that created a call.
type CallInfo struct {
	ID         string              `json:"id"`
	Direction  string              `json:"direction"`
	Number     string              `json:"number"`
	Attempt    int                 `json:"attempt"`
	From       string              `json:"from"`
	To         string              `json:"to"`
	RequestURI string              `json:"request_uri"`
	SIPCallID  string              `json:"sip_call_id"`
	Source     netip.AddrPort      `json:"source"`
	Transport  string              `json:"transport"`
	Headers    map[string][]string `json:"headers,omitempty"`
	Codecs     []string            `json:"codecs,omitempty"`
}

// Call is one SIP dialog.
type Call interface {
	ID() string
	Info() CallInfo
	State() CallState

	// Ring sends 180 Ringing (inbound calls).
	Ring(ctx context.Context, headers ...Header) error
	// EarlyMedia sends 183 Session Progress with the SDP answer and starts
	// media before the answer (inbound calls); call.early_media follows.
	// Audio, playback, recording and RFC 4733 DTMF work from then on.
	// Answer or Reject end the early phase as usual.
	EarlyMedia(ctx context.Context, headers ...Header) error
	// Answer sends 200 OK with SDP and waits for the ACK.
	Answer(ctx context.Context, headers ...Header) error
	// Reject sends a final 3xx-6xx response.
	Reject(ctx context.Context, code int, reason string, headers ...Header) error
	// Ignore keeps an inbound call open after 100 Trying without sending a
	// final response (cancels unattended timeout and suppresses auto-480).
	Ignore(ctx context.Context) error
	// Challenge sends a 401 or 407 Digest challenge on an inbound call.
	Challenge(ctx context.Context, req ChallengeRequest) error
	// Hold places an established call on hold via re-INVITE (a=sendonly).
	Hold(ctx context.Context) error
	// Unhold resumes an established call from hold via re-INVITE (a=sendrecv).
	Unhold(ctx context.Context) error
	// Refer sends an in-dialog RFC 3515 REFER request.
	Refer(ctx context.Context, req ReferRequest) error
	// Request sends an arbitrary in-dialog SIP request and returns the response.
	Request(ctx context.Context, req SIPRequest) (SIPResponse, error)
	// Respond answers an inbound in-dialog SIP request reported by call.request.
	Respond(ctx context.Context, req SIPRespondRequest) error
	// Hangup sends BYE when answered. Before the answer it rejects an
	// inbound call with 480 and cancels an outbound one.
	Hangup(ctx context.Context, headers ...Header) error

	// Audio yields downlink frames in the session's format. The channel is
	// closed when the call ends. Slow readers lose the oldest frames. Frames
	// are pooled: Release each one once done with it to spare the garbage
	// collector (see AudioFrame).
	Audio() <-chan AudioFrame
	// SendAudio queues one uplink frame; the platform paces it at 20 ms.
	SendAudio(ctx context.Context, frame AudioFrame) error
	// Mark queues a marker; media.mark is emitted when playback reaches it.
	Mark(ctx context.Context, name string) error
	// ClearAudio drops uplink audio that has not been sent yet.
	ClearAudio(ctx context.Context) error
	// Play queues an uploaded asset; media.play_done follows when it finishes.
	Play(ctx context.Context, req PlayRequest) error
	// DetectSpeech enables speech detection on the downlink, or disables it when cfg is nil.
	DetectSpeech(ctx context.Context, cfg *audio.SpeechConfig) error
	// StartRecording records both directions to a stereo WAV.
	StartRecording(ctx context.Context, req RecordRequest) error
	// StopRecording finishes the recording; recording.ready follows.
	StopRecording(ctx context.Context) error
	// SendDTMF queues digits and returns; media.dtmf_tx follows for each
	// digit once it was sent. RFC 4733 digits keep their place among the
	// queued audio; INFO digits are sent at once, one after the other.
	SendDTMF(ctx context.Context, req DTMFRequest) error

	// Done is closed when the call has ended.
	Done() <-chan struct{}
}

// PlayRequest plays an uploaded asset.
type PlayRequest struct {
	AssetID string `json:"asset_id"`
	Loop    bool   `json:"loop,omitempty"`
}

// DTMF methods.
const (
	// DTMFRFC4733 sends telephone-event RTP packets (RFC 4733). The call
	// must have negotiated telephone-event.
	DTMFRFC4733 = "rfc4733"
	// DTMFInfo sends SIP INFO requests (application/dtmf-relay).
	DTMFInfo = "info"
)

// DTMFDigits are the digits DTMF can carry, in RFC 4733 event order.
const DTMFDigits = "0123456789*#ABCD"

// DTMFRequest sends digits.
type DTMFRequest struct {
	// Digits are 0-9, *, # and A-D.
	Digits string `json:"digits"`
	// Method is DTMFRFC4733 (the default) or DTMFInfo.
	Method string `json:"method,omitempty"`
	// Duration is the length of each digit: 40 ms to 2 s, 100 ms if zero.
	// RFC 4733 rounds it up to whole 20 ms packets.
	Duration time.Duration `json:"duration,omitempty"`
	// Gap is the pause after each digit: up to 2 s, 100 ms if zero.
	Gap time.Duration `json:"gap,omitempty"`
}

// Normalize checks the request and fills in the defaults.
func (r DTMFRequest) Normalize() (DTMFRequest, error) {
	r.Digits = strings.ToUpper(r.Digits)
	r.Method = cmp.Or(r.Method, DTMFRFC4733)
	r.Duration = cmp.Or(r.Duration, 100*time.Millisecond)
	r.Gap = cmp.Or(r.Gap, 100*time.Millisecond)
	switch {
	case r.Digits == "":
		return r, fmt.Errorf("sipstage: no DTMF digits")
	case strings.Trim(r.Digits, DTMFDigits) != "":
		return r, fmt.Errorf("sipstage: DTMF digits %q: only %s", r.Digits, DTMFDigits)
	case r.Method != DTMFRFC4733 && r.Method != DTMFInfo:
		return r, fmt.Errorf("sipstage: DTMF method %q: %s or %s", r.Method, DTMFRFC4733, DTMFInfo)
	case r.Duration < 40*time.Millisecond || r.Duration > 2*time.Second:
		return r, fmt.Errorf("sipstage: DTMF duration %s: 40ms to 2s", r.Duration)
	case r.Gap < 0 || r.Gap > 2*time.Second:
		return r, fmt.Errorf("sipstage: DTMF gap %s: up to 2s", r.Gap)
	}
	return r, nil
}

// RecordRequest starts a recording.
type RecordRequest struct {
	// Retention keeps the file this long; zero uses the platform default.
	Retention time.Duration `json:"retention,omitempty"`
}

// ChallengeRequest sends a 401 or 407 Digest challenge on an inbound call.
type ChallengeRequest struct {
	// Code is 401 (default) or 407.
	Code int `json:"code,omitempty"`
	// Realm is the Digest realm (defaults to "sipstage").
	Realm string `json:"realm,omitempty"`
	// Nonce is the Digest nonce; a random one is generated when empty.
	Nonce string `json:"nonce,omitempty"`
	// Algorithm is MD5 (default) or SHA-256.
	Algorithm string `json:"algorithm,omitempty"`
	// Headers are extra SIP headers added to the challenge response.
	Headers []Header `json:"headers,omitempty"`
}

// ReferRequest sends an in-dialog RFC 3515 REFER.
type ReferRequest struct {
	// ReferTo is the Refer-To target URI.
	ReferTo string `json:"refer_to"`
	// Headers are extra SIP headers added to the REFER.
	Headers []Header `json:"headers,omitempty"`
}

// SIPRequest sends an arbitrary in-dialog SIP request.
type SIPRequest struct {
	Method      string   `json:"method"`
	Headers     []Header `json:"headers,omitempty"`
	ContentType string   `json:"content_type,omitempty"`
	Body        string   `json:"body,omitempty"`
}

// SIPResponse is the remote peer's response to Call.Request.
type SIPResponse struct {
	Code    int                 `json:"code"`
	Reason  string              `json:"reason"`
	Headers map[string][]string `json:"headers,omitempty"`
	Body    string              `json:"body,omitempty"`
}

// SIPRespondRequest answers an inbound in-dialog request reported by call.request.
type SIPRespondRequest struct {
	RequestID   string   `json:"request_id"`
	Code        int      `json:"code"`
	Reason      string   `json:"reason,omitempty"`
	Headers     []Header `json:"headers,omitempty"`
	ContentType string   `json:"content_type,omitempty"`
	Body        string   `json:"body,omitempty"`
}
