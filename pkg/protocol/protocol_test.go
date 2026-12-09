package protocol

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wnnce/sipstage/pkg/sipstage"
)

func TestFrameRoundTrip(t *testing.T) {
	f := Frame{Type: TypeCommand, Encoding: EncodingJSON, Payload: []byte(`{"id":"1"}`)}
	raw := f.Marshal()
	assert.Equal(t, []byte{'S', 'P', 0x02, 0x01, 0, 0, 0, 10}, raw[:HeaderSize])
	got, err := Decode(raw)
	require.NoError(t, err)
	assert.Equal(t, f, got)
}

func TestDecodeRejectsBadFrames(t *testing.T) {
	_, err := Decode([]byte{'S', 'P'})
	assert.ErrorIs(t, err, ErrShortFrame)
	_, err = Decode([]byte{'V', 'C', 1, 0, 0, 0, 0, 0})
	assert.ErrorIs(t, err, ErrBadMagic)
	_, err = Decode([]byte{'S', 'P', 1, 0, 0, 0, 0, 5, 1})
	assert.ErrorIs(t, err, ErrSizeMismatch)
}

func TestAudioRoundTrip(t *testing.T) {
	in := sipstage.AudioFrame{
		At: 1830 * time.Millisecond, RTPTimestamp: 160, Seq: 65535,
		Flags: sipstage.FlagGap | sipstage.FlagMarker, Format: sipstage.AudioPCMA, Data: []byte{1, 2, 3},
	}
	f, err := AudioFrame(in)
	require.NoError(t, err)
	assert.Len(t, f.Payload, AudioHeaderSize+3)
	decoded, err := Decode(f.Marshal())
	require.NoError(t, err)
	out, err := DecodeAudio(decoded.Payload)
	require.NoError(t, err)
	assert.Equal(t, in, out)

	_, err = AudioFrame(sipstage.AudioFrame{Format: "opus"})
	assert.ErrorIs(t, err, ErrUnknownFormat)
	_, err = DecodeAudio(make([]byte, 4))
	assert.ErrorIs(t, err, ErrShortAudio)
}

func TestEventRoundTrip(t *testing.T) {
	in := &sipstage.CallEnded{
		EventHeader: sipstage.EventHeader{Seq: 9, At: 2 * time.Second, CallID: "c_1"},
		Cause:       sipstage.CauseRemoteHangup,
		Duration:    time.Second,
		Stats:       sipstage.RTPStats{RxPackets: 50},
	}
	f, err := EventFrame(in)
	require.NoError(t, err)

	var generic map[string]any
	require.NoError(t, json.Unmarshal(f.Payload, &generic))
	assert.Equal(t, "call.ended", generic["type"])
	assert.InDelta(t, 2e9, generic["ts_ns"], 0)

	ack, out, err := DecodeEventPayload(f.Payload)
	require.NoError(t, err)
	assert.Nil(t, ack)
	assert.Equal(t, in, out)
}

func TestKindDependsOnFields(t *testing.T) {
	for _, e := range []sipstage.Event{
		&sipstage.SIPMessage{Direction: "tx", Message: "BYE"},
		&sipstage.MediaSpeech{Start: true},
		&sipstage.MediaFirstPacket{Direction: "tx"},
	} {
		f, err := EventFrame(e)
		require.NoError(t, err)
		_, out, err := DecodeEventPayload(f.Payload)
		require.NoError(t, err)
		assert.Equal(t, e.Kind(), out.Kind())
		assert.Equal(t, e, out)
	}
}

func TestAckAndError(t *testing.T) {
	f, err := AckFrame("7", SessionInfo{SessionID: "s_1"})
	require.NoError(t, err)
	ack, ev, err := DecodeEventPayload(f.Payload)
	require.NoError(t, err)
	require.NotNil(t, ack)
	assert.Nil(t, ev)
	assert.Equal(t, "7", ack.ID)
	var info SessionInfo
	require.NoError(t, json.Unmarshal(ack.Result, &info))
	assert.Equal(t, "s_1", info.SessionID)

	ef := ErrorFrame("8", sipstage.ErrNumberInUse)
	var wire Error
	require.NoError(t, json.Unmarshal(ef.Payload, &wire))
	assert.Equal(t, "8", wire.ID)
	assert.ErrorIs(t, wire.Err(), sipstage.ErrNumberInUse)
}

func TestDecodeParams(t *testing.T) {
	var r CallReject
	require.NoError(t, DecodeParams(Command{Type: CmdCallReject, Params: json.RawMessage(`{"code":486}`)}, &r))
	assert.Equal(t, 486, r.Code)
	require.NoError(t, DecodeParams(Command{Type: CmdCallHangup}, &r))
	err := DecodeParams(Command{Type: CmdCallReject, Params: json.RawMessage(`{"code":"x"}`)}, &r)
	assert.ErrorIs(t, err, sipstage.ErrInvalidArgument)
}

func TestUnknownEvent(t *testing.T) {
	_, _, err := DecodeEventPayload([]byte(`{"type":"nope"}`))
	assert.Error(t, err)
}

func FuzzDecode(f *testing.F) {
	audio, _ := AudioFrame(sipstage.AudioFrame{Format: sipstage.AudioPCM8k, Data: []byte{1, 2}})
	f.Add(audio.Marshal())
	f.Add(Frame{Type: TypeEvent, Encoding: EncodingJSON, Payload: []byte(`{"type":"call.ended","seq":1}`)}.Marshal())
	f.Add([]byte("SP"))
	f.Fuzz(func(t *testing.T, b []byte) {
		fr, err := Decode(b)
		if err != nil {
			return
		}
		switch fr.Type {
		case TypeAudio:
			if a, err := DecodeAudio(fr.Payload); err == nil {
				back, err := AudioFrame(a)
				require.NoError(t, err)
				assert.Equal(t, fr.Payload, back.Payload)
			}
		case TypeEvent:
			_, _, _ = DecodeEventPayload(fr.Payload)
		case TypeCommand:
			var c Command
			_ = json.Unmarshal(fr.Payload, &c)
		}
	})
}

// The prefix followed by the data is the encoded frame.
func TestAudioPrefix(t *testing.T) {
	f := sipstage.AudioFrame{At: 1500 * time.Millisecond, RTPTimestamp: 160, Seq: 7, Flags: sipstage.FlagGap, Format: sipstage.AudioPCMA, Data: []byte{1, 2, 3}}
	prefix, err := AudioPrefix(f)
	require.NoError(t, err)
	whole, err := AudioFrame(f)
	require.NoError(t, err)
	assert.Equal(t, whole.Marshal(), append(prefix[:], f.Data...))

	decoded, err := Decode(whole.Marshal())
	require.NoError(t, err)
	back, err := DecodeAudio(decoded.Payload)
	require.NoError(t, err)
	assert.Equal(t, f, back)
}
