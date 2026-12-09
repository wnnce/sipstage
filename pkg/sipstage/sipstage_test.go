package sipstage

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wnnce/sipstage/pkg/buf"
)

func TestAudioFormatValidation(t *testing.T) {
	for _, tc := range []struct {
		format           AudioFormat
		downlink, uplink bool
	}{
		{format: "", downlink: true},
		{format: AudioNone, downlink: true},
		{format: AudioPCM8k, downlink: true, uplink: true},
		{format: AudioPCM16k, downlink: true, uplink: true},
		{format: AudioG711, downlink: true},
		{format: AudioPCMU, uplink: true},
		{format: AudioPCMA, uplink: true},
		{format: "opus"},
	} {
		t.Run(fmt.Sprintf("%q", tc.format), func(t *testing.T) {
			if tc.downlink {
				assert.NoError(t, tc.format.ValidateDownlink())
			} else {
				assert.Error(t, tc.format.ValidateDownlink())
			}
			if tc.uplink {
				assert.NoError(t, tc.format.ValidateUplink())
			} else {
				assert.Error(t, tc.format.ValidateUplink())
			}
		})
	}
}

func TestErrorsMatchByCode(t *testing.T) {
	t.Run("same code from the wire", func(t *testing.T) {
		decoded := &Error{Code: ErrNotFound.Code, Message: "call c1 not found"}
		assert.ErrorIs(t, decoded, ErrNotFound)
		assert.NotErrorIs(t, decoded, ErrCallEnded)
	})
	t.Run("wrapped", func(t *testing.T) {
		err := fmt.Errorf("engine: answer: %w", ErrMediaBusy)
		assert.ErrorIs(t, err, ErrMediaBusy)
		assert.Equal(t, "media_busy", CodeOf(err))
	})
	t.Run("foreign error is internal", func(t *testing.T) {
		assert.Equal(t, ErrInternal.Code, CodeOf(errors.New("boom")))
		assert.NotErrorIs(t, errors.New("not_found"), ErrNotFound)
	})
	t.Run("message carries the package prefix", func(t *testing.T) {
		assert.Equal(t, "sipstage: session is closed", ErrSessionClosed.Error())
	})
}

// Every kind a decoder can build reports the same kind back, so events
// survive an encode/decode round trip.
func TestNewEventKindRoundTrip(t *testing.T) {
	kinds := []string{
		KindEventsGap, KindNumberReserved, KindNumberReleased,
		KindCallIncoming, KindCallDialing, KindCallProgress, KindCallEarlyMedia,
		KindCallAnswered, KindCallReoffer, KindCallEnded,
		KindSIPRx, KindSIPTx,
		KindMediaFirstRx, KindMediaFirstTx, KindMediaMark,
		KindMediaSpeechStart, KindMediaSpeechStop, KindMediaStats,
		KindMediaUnderrun, KindMediaTimeout, KindMediaPlayDone,
		KindMediaDTMFRx, KindMediaDTMFTx, KindRecordingReady,
	}
	for _, kind := range kinds {
		t.Run(kind, func(t *testing.T) {
			e, ok := NewEvent(kind)
			require.True(t, ok)
			assert.Equal(t, kind, e.Kind())
			assert.NotNil(t, e.Header())
		})
	}
	t.Run("unknown", func(t *testing.T) {
		_, ok := NewEvent("call.teleported")
		assert.False(t, ok)
	})
}

func TestDirectionalEventKinds(t *testing.T) {
	for _, tc := range []struct {
		event Event
		want  string
	}{
		{&SIPMessage{Direction: "tx"}, KindSIPTx},
		{&SIPMessage{Direction: "rx"}, KindSIPRx},
		{&MediaFirstPacket{Direction: "tx"}, KindMediaFirstTx},
		{&MediaFirstPacket{Direction: "rx"}, KindMediaFirstRx},
		{&MediaDTMF{Direction: "tx"}, KindMediaDTMFTx},
		{&MediaDTMF{Direction: "rx"}, KindMediaDTMFRx},
		{&MediaSpeech{Start: true}, KindMediaSpeechStart},
		{&MediaSpeech{}, KindMediaSpeechStop},
	} {
		t.Run(tc.want, func(t *testing.T) {
			assert.Equal(t, tc.want, tc.event.Kind())
		})
	}
}

func TestAudioFrameBuffers(t *testing.T) {
	t.Run("unpooled frame ignores reference counting", func(t *testing.T) {
		f := AudioFrame{Format: AudioPCM8k, Data: []byte{1, 2}}
		assert.NotPanics(t, func() {
			f.Retain().Release()
			f.Release()
			f.Release()
		})
		m := f.Mutable()
		m.Data[0] = 9
		assert.Equal(t, byte(9), f.Data[0], "unpooled frames are written in place")
	})
	t.Run("sole holder writes in place", func(t *testing.T) {
		f := AudioFrame{Format: AudioPCM8k}.WithBuffer(buf.Copy([]byte{1, 2}))
		m := f.Mutable()
		m.Data[0] = 9
		assert.Equal(t, byte(9), f.Data[0])
		m.Release()
	})
	t.Run("shared frame is copied on write", func(t *testing.T) {
		f := AudioFrame{Format: AudioPCM8k}.WithBuffer(buf.Copy([]byte{1, 2}))
		other := f.Retain()
		m := f.Mutable()
		m.Data[0] = 9
		assert.Equal(t, []byte{1, 2}, other.Data, "the other holder's view is unchanged")
		assert.Equal(t, []byte{9, 2}, m.Data)
		m.Release()
		other.Release()
	})
	t.Run("retained frame outlives one release", func(t *testing.T) {
		f := AudioFrame{}.WithBuffer(buf.Copy([]byte("pcm")))
		f.Retain()
		f.Release()
		assert.Equal(t, []byte("pcm"), f.Data)
		f.Release()
	})
}
