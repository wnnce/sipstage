// Package port declares what the engine needs from its adapters (SIP,
// media, storage, observers) and the types they exchange. Adapters depend on
// this package only, not on the engine; internal/app checks at compile time
// that they implement it.
package port

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/wnnce/sipstage/pkg/audio"
	"github.com/wnnce/sipstage/pkg/sipstage"
)

// Dialog is what both directions of a SIP dialog provide.
type Dialog interface {
	// Bye ends an answered dialog.
	Bye(ctx context.Context, headers []sipstage.Header) error
	// Done is closed when the dialog ends for any reason, including a
	// remote BYE or CANCEL.
	Done() <-chan struct{}
	// Trace delivers the dialog's raw SIP messages to sink, starting with
	// the INVITE. A nil sink stops tracing and drops what was buffered.
	Trace(sink func(sipstage.SIPMessage))
	// Handle sets the handlers for requests inside the established dialog.
	// Until then, offers are refused with 488.
	Handle(h DialogHandlers)
	// SendDTMF sends one digit in a SIP INFO (application/dtmf-relay) and
	// waits for the response; a non-2xx response is an error.
	SendDTMF(ctx context.Context, digit rune, duration time.Duration) error
	// Reinvite sends an in-dialog INVITE with sdp, acknowledges a 2xx with
	// ACK, and returns the remote SDP answer.
	Reinvite(ctx context.Context, sdp []byte, headers []sipstage.Header) ([]byte, error)
	// Refer sends an in-dialog REFER with Refer-To.
	Refer(ctx context.Context, referTo string, headers []sipstage.Header) error
	// Request sends an arbitrary in-dialog SIP request and returns the response.
	Request(ctx context.Context, req sipstage.SIPRequest) (sipstage.SIPResponse, error)
}

// InboundRequest is an arbitrary in-dialog SIP request handed to DialogHandlers.Request.
type InboundRequest struct {
	Method      string
	Headers     map[string][]string
	ContentType string
	Body        string
}

// DialogHandlers receive requests inside an established dialog. They run
// on the SIP stack's goroutine; a nil handler refuses its requests.
type DialogHandlers struct {
	// Reoffer answers an SDP offer (re-INVITE, UPDATE), or returns an
	// error to refuse it with 488.
	Reoffer func(method string, offer []byte) ([]byte, error)
	// DTMF receives a digit from a SIP INFO.
	DTMF func(digit rune, duration time.Duration)
	// Refer receives an in-dialog REFER (replied 202 Accepted).
	Refer func(referTo string, headers map[string][]string)
	// Request handles any other in-dialog SIP request and returns the response to send.
	Request func(ctx context.Context, req InboundRequest) sipstage.SIPRespondRequest
	// LocalSDP returns the call's current local SDP (reflecting hold state),
	// used when refreshing a session timer with re-INVITE.
	LocalSDP func() []byte
}

// InboundDialog is the SIP side of an inbound call.
type InboundDialog interface {
	Dialog
	// Info describes the INVITE. ID and Attempt are filled by the engine.
	Info() sipstage.CallInfo
	// Offer returns the SDP offer of the INVITE.
	Offer() []byte
	// Respond sends a provisional or a non-2xx final response.
	Respond(code int, reason string, headers []sipstage.Header) error
	// EarlyMedia sends 183 Session Progress with sdp.
	EarlyMedia(sdp []byte, headers []sipstage.Header) error
	// Answer sends 200 OK with sdp and waits for the ACK.
	Answer(sdp []byte, headers []sipstage.Header) error
}

// DialTarget is what the engine checks before placing a call.
type DialTarget struct {
	// Host is the host of the target URI, without port.
	Host string
	// Transport is udp, tcp or tls.
	Transport string
}

// Dialer places outbound calls.
type Dialer interface {
	// Target parses a target URI and optional outbound proxy URI, returning
	// the effective next-hop host and transport. An invalid URI returns an
	// error wrapping sipstage.ErrInvalidArgument.
	Target(uri, proxy string) (DialTarget, error)
	// Dial sends an INVITE carrying offer and returns once it is on its way.
	Dial(ctx context.Context, req sipstage.DialRequest, offer []byte) (OutboundDialog, error)
}

// RegistrationOptions configures one SIP REGISTER loop managed by Registrar.
type RegistrationOptions struct {
	ID          string
	ContactUser string
	Request     sipstage.RegisterRequest
	// OnActive is called after each successful background renewal.
	OnActive func(expires time.Duration, expiresAt time.Time)
	// OnFailed is called when a background renewal fails; the loop retries.
	OnFailed func(code int, reason, errMsg string)
}

// RegistrationResult is the outcome of the initial REGISTER.
type RegistrationResult struct {
	Registrar string
	Transport string
	Expires   time.Duration
	ExpiresAt time.Time
}

// Registration is one active SIP registration managed by the SIP adapter.
type Registration interface {
	// Unregister stops renewals and sends REGISTER with Expires: 0.
	Unregister(ctx context.Context) error
	// Done is closed once the renewal loop and deregistration finish.
	Done() <-chan struct{}
}

// Registrar sends SIP REGISTER requests and maintains their renewals.
type Registrar interface {
	// RegisterTarget validates req's AOR, Registrar and Proxy and returns the
	// effective next-hop host and transport for authorization.
	RegisterTarget(req sipstage.RegisterRequest) (DialTarget, error)
	// Register performs the initial REGISTER using callCtx and, on success,
	// runs background renewals bound to regCtx until regCtx is cancelled or
	// Unregister is called.
	Register(regCtx, callCtx context.Context, opts RegistrationOptions) (Registration, RegistrationResult, error)
}

// OutboundDialog is the SIP side of an outbound call.
type OutboundDialog interface {
	Dialog
	// Info describes the INVITE that was sent.
	Info() sipstage.CallInfo
	// WaitAnswer blocks until the final response and returns the SDP answer.
	// Provisional responses are passed to onProgress with their SDP, if
	// any (early media). A non-2xx response returns a *RejectedError.
	// Cancelling ctx sends CANCEL.
	WaitAnswer(ctx context.Context, onProgress func(code int, reason string, sdp []byte)) ([]byte, error)
	// Ack acknowledges the 2xx.
	Ack(ctx context.Context) error
	// Close releases the dialog's resources once the call has ended.
	Close()
}

// RejectedError reports a non-2xx final response to an outbound INVITE.
type RejectedError struct {
	Code   int
	Reason string
}

func (e *RejectedError) Error() string { return fmt.Sprintf("rejected with %d %s", e.Code, e.Reason) }

// MediaOptions configures the media of one call.
type MediaOptions struct {
	// Epoch is the session start; event and frame times are relative to it.
	Epoch time.Time
	// Downlink is the frame format delivered to OnFrame.
	Downlink sipstage.AudioFormat
	// Codecs is the codec preference (sipstage.NormalizeCodecs); empty
	// means sipstage.DefaultCodecs.
	Codecs []string
	// Timeout is how long without RTP before media.timeout is emitted.
	Timeout time.Duration
	// StatsInterval is how often media.stats is emitted.
	StatsInterval time.Duration
	// RTCPInterval is how often a sender report is sent; zero means 5 s.
	RTCPInterval time.Duration
	// OnFrame receives downlink frames. It must not block.
	OnFrame func(sipstage.AudioFrame)
	// OnEvent receives media events with At set. It must not block.
	OnEvent func(sipstage.Event)
	// SRTP is the encryption policy; SDP that does not fit it is refused.
	SRTP sipstage.SRTPMode
}

// MediaFactory creates the media of a call.
type MediaFactory interface {
	NewMedia(ctx context.Context, opts MediaOptions) (Media, error)
}

// Media is the RTP side of a call. All methods are safe for concurrent use.
type Media interface {
	// Answer applies a remote offer and returns the local SDP answer.
	Answer(offer []byte) ([]byte, error)
	// Offer returns a local SDP offer for an outbound call.
	Offer() ([]byte, error)
	// Accept applies the remote SDP answer to an offer. After early media,
	// the answer of the 200 must keep the media as it is (or be empty).
	Accept(answer []byte) error
	// Reoffer answers an offer received after the call was established. An
	// empty offer asks for the current local SDP.
	Reoffer(offer []byte) ([]byte, error)
	// HoldOffer builds a local SDP offer for hold (a=sendonly) or unhold
	// (a=sendrecv) with an incremented origin version.
	HoldOffer(hold bool) ([]byte, error)
	// ApplyHold updates local hold state after a hold/unhold re-INVITE succeeds.
	ApplyHold(hold bool, localOffer []byte)
	// LocalSDP returns the call's current local SDP.
	LocalSDP() []byte
	// Start begins sending and receiving RTP.
	Start()
	Codec() string
	// SRTP reports whether the negotiated media is encrypted.
	SRTP() bool
	LocalAddr() string
	RemoteAddr() string
	// Send queues one uplink frame.
	Send(frame sipstage.AudioFrame) error
	Mark(name string)
	Clear()
	// SendDTMF queues digits (sipstage.DTMFDigits) as RFC 4733 events. It
	// fails with ErrInvalidState if telephone-event was not negotiated.
	SendDTMF(digits string, duration, gap time.Duration) error
	// Play queues a clip, converted to the call's sample rate;
	// media.play_done follows.
	Play(assetID string, clip Clip, loop bool)
	DetectSpeech(cfg *audio.SpeechConfig)
	// StartRecording writes both directions to w as a stereo WAV at the
	// call's sample rate.
	StartRecording(w io.WriteSeeker) error
	// StopRecording finishes the WAV and returns its duration.
	StopRecording() (time.Duration, error)
	Stats() sipstage.RTPStats
	// Close stops media and waits for its goroutines.
	Close()
}

// Clip is mono audio at an 8 or 16 kHz sample rate.
type Clip struct {
	Samples []int16
	Rate    int
}

// Duration is how long the clip plays.
func (c Clip) Duration() time.Duration {
	if c.Rate == 0 {
		return 0
	}
	return time.Duration(len(c.Samples)) * time.Second / time.Duration(c.Rate)
}

// AssetStore loads uploaded audio.
type AssetStore interface {
	LoadAsset(owner, id string) (Clip, error)
}

// RecordingStore creates recording files.
type RecordingStore interface {
	CreateRecording(owner, callID string, retention time.Duration) (Recording, error)
}

// Recording is a recording file being written.
type Recording interface {
	io.WriteSeeker
	ID() string
	// Commit closes the file and makes it available.
	Commit(duration time.Duration) error
	// Abort closes and deletes the file.
	Abort()
}

// Observer receives every event of every session, e.g. to keep history,
// in the order they were emitted. It is called from one goroutine of its
// own; while it is slow, events queue up and, past a bound, are dropped.
type Observer interface {
	Observe(owner, sessionID string, e sipstage.Event)
}
