package media

import (
	"errors"
	"fmt"

	"github.com/wnnce/sipstage/pkg/sipstage"
)

// ErrSRTPMismatch means the remote SDP does not fit the call's SRTP mode.
var ErrSRTPMismatch = errors.New("media: srtp mismatch")

// SDP media profiles. Others, such as DTLS-SRTP (UDP/TLS/RTP/SAVP), are
// refused rather than half supported.
const (
	profilePlain  = "RTP/AVP"
	profileSecure = "RTP/SAVP"
)

// srtpUsed checks the profile of a remote SDP against the mode and reports
// whether media will be encrypted. secureAllowed tells whether RTP/SAVP is
// acceptable here: always when answering unless the mode is off, and only
// if we offered it when reading an answer.
func srtpUsed(mode sipstage.SRTPMode, remoteSDP []byte, secureAllowed bool) (bool, error) {
	profile := parseAudio(remoteSDP).profile
	switch {
	case profile != profilePlain && profile != profileSecure:
		return false, fmt.Errorf("media: unsupported media profile %q: %w", profile, ErrSRTPMismatch)
	case profile == profileSecure && !secureAllowed:
		return false, fmt.Errorf("media: remote uses srtp but srtp is %s here: %w", mode, ErrSRTPMismatch)
	case profile == profilePlain && mode == sipstage.SRTPRequired:
		return false, fmt.Errorf("media: remote uses plain rtp but srtp is required: %w", ErrSRTPMismatch)
	}
	return profile == profileSecure, nil
}
