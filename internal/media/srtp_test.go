package media

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wnnce/sipstage/pkg/sipstage"
)

func sdpWith(profile string) []byte {
	return fmt.Appendf(nil, "v=0\r\nc=IN IP4 127.0.0.1\r\nm=audio 30000 %s 8 101\r\na=rtpmap:8 PCMA/8000\r\n", profile)
}

func TestSRTPUsed(t *testing.T) {
	plain, secure := sdpWith(profilePlain), sdpWith(profileSecure)
	for _, tc := range []struct {
		name          string
		mode          sipstage.SRTPMode
		sdp           []byte
		secureAllowed bool
		want          bool
		wantErr       bool
	}{
		{"off accepts plain", sipstage.SRTPOff, plain, false, false, false},
		{"off refuses srtp", sipstage.SRTPOff, secure, false, false, true},
		{"optional answers plain", sipstage.SRTPOptional, plain, true, false, false},
		{"optional answers srtp", sipstage.SRTPOptional, secure, true, true, false},
		{"optional offer gets srtp answer", sipstage.SRTPOptional, secure, false, false, true},
		{"required accepts srtp", sipstage.SRTPRequired, secure, true, true, false},
		{"required refuses plain", sipstage.SRTPRequired, plain, true, false, true},
		{"dtls is refused", sipstage.SRTPRequired, sdpWith("UDP/TLS/RTP/SAVP"), true, false, true},
		{"no audio line", sipstage.SRTPOff, []byte("v=0\r\n"), false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := srtpUsed(tc.mode, tc.sdp, tc.secureAllowed)
			if tc.wantErr {
				require.ErrorIs(t, err, ErrSRTPMismatch)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}
