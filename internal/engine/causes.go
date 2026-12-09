package engine

import (
	"context"
	"errors"

	"github.com/wnnce/sipstage/pkg/sipstage"
)

// Cancellation causes. A call's ctx is cancelled with one of these, and
// context.Cause becomes the cause in call.ended.
var (
	errLocalHangup   = errors.New("engine: local hangup")
	errRemoteHangup  = errors.New("engine: remote hangup")
	errRemoteCancel  = errors.New("engine: remote cancel")
	errRejected      = errors.New("engine: rejected")
	errNoAnswer      = errors.New("engine: not answered in time")
	errUnattended    = errors.New("engine: unattended")
	errMaxDuration   = errors.New("engine: max call duration reached")
	errSessionClosed = errors.New("engine: session closed")
	errShutdown      = errors.New("engine: shutting down")
)

var allCauses = []string{
	sipstage.CauseLocalHangup, sipstage.CauseRemoteHangup, sipstage.CauseRemoteCancel,
	sipstage.CauseRejected, sipstage.CauseNoAnswer, sipstage.CauseUnattended, sipstage.CauseSessionClosed,
	sipstage.CauseShutdown, sipstage.CauseMaxDuration, sipstage.CauseError,
}

// causeName maps a cancellation cause to its public name.
func causeName(err error) string {
	switch {
	case errors.Is(err, errLocalHangup):
		return sipstage.CauseLocalHangup
	case errors.Is(err, errRemoteHangup):
		return sipstage.CauseRemoteHangup
	case errors.Is(err, errRemoteCancel):
		return sipstage.CauseRemoteCancel
	case errors.Is(err, errRejected):
		return sipstage.CauseRejected
	case errors.Is(err, errNoAnswer):
		return sipstage.CauseNoAnswer
	case errors.Is(err, errUnattended):
		return sipstage.CauseUnattended
	case errors.Is(err, errMaxDuration):
		return sipstage.CauseMaxDuration
	case errors.Is(err, errSessionClosed):
		return sipstage.CauseSessionClosed
	case errors.Is(err, errShutdown), errors.Is(err, context.Canceled):
		// A plain Canceled comes from the process root ctx (e.g. SIGTERM).
		return sipstage.CauseShutdown
	}
	return sipstage.CauseError
}
