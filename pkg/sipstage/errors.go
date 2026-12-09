package sipstage

import "errors"

// Error is a platform error with a stable code. Errors cross the wire as
// codes, so errors.Is works the same in-process and remotely.
type Error struct {
	Code    string
	Message string
}

func (e *Error) Error() string { return "sipstage: " + e.Message }

// Is matches errors by code.
func (e *Error) Is(target error) bool {
	t, ok := target.(*Error)
	return ok && t.Code == e.Code
}

// Platform errors.
var (
	ErrInvalidArgument = &Error{Code: "invalid_argument", Message: "invalid argument"}
	ErrNotFound        = &Error{Code: "not_found", Message: "not found"}
	ErrNumberInUse     = &Error{Code: "number_in_use", Message: "number is already reserved"}
	ErrNumberForbidden = &Error{Code: "number_forbidden", Message: "number is outside the allowed ranges"}
	ErrDialForbidden   = &Error{Code: "dial_forbidden", Message: "target is outside the allowed dial targets"}
	ErrPoolFull        = &Error{Code: "pool_full", Message: "too many active reservations"}
	ErrInvalidState    = &Error{Code: "invalid_state", Message: "operation not allowed in the current call state"}
	ErrMediaBusy       = &Error{Code: "media_busy", Message: "another call of this session already has media"}
	ErrCallEnded       = &Error{Code: "call_ended", Message: "call has ended"}
	ErrSessionClosed   = &Error{Code: "session_closed", Message: "session is closed"}
	ErrUnauthorized    = &Error{Code: "unauthorized", Message: "unauthorized"}
	ErrInternal        = &Error{Code: "internal", Message: "internal error"}
)

// CodeOf returns the code of the platform error wrapped in err, or
// ErrInternal's code for any other error.
func CodeOf(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	return ErrInternal.Code
}
