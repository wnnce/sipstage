package protocol

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wnnce/sipstage/pkg/audio"
	"github.com/wnnce/sipstage/pkg/sipstage"
)

type captureWriter struct {
	op   Opcode
	data []byte
}

func (w *captureWriter) Write(p Packet) error {
	w.op = p.Op
	w.data = w.data[:0]
	w.data = append(w.data, p.Head[:p.HeadLen]...)
	w.data = append(w.data, p.Body...)
	return nil
}

func allCodecs() []Codec {
	return []Codec{NewBinaryV1(), NewJSONV1()}
}

func TestRegistry(t *testing.T) {
	r := DefaultRegistry()
	assert.Equal(t, []string{SubprotocolBinaryV1, SubprotocolJSONV1}, r.Subprotocols())

	c, ok := r.New(SubprotocolBinaryV1)
	require.True(t, ok)
	assert.Equal(t, SubprotocolBinaryV1, c.Subprotocol())

	c, ok = r.New(SubprotocolJSONV1)
	require.True(t, ok)
	assert.Equal(t, SubprotocolJSONV1, c.Subprotocol())

	_, ok = r.New("sipstage.v99")
	assert.False(t, ok)
}

func TestAudioRoundTrip(t *testing.T) {
	in := sipstage.AudioFrame{
		At: 1830 * time.Millisecond, RTPTimestamp: 160, Seq: 65535,
		Flags: sipstage.FlagGap | sipstage.FlagMarker, Format: sipstage.AudioPCMA, Data: []byte{1, 2, 3},
	}
	for _, c := range allCodecs() {
		t.Run(c.Subprotocol(), func(t *testing.T) {
			var w captureWriter
			require.NoError(t, c.WriteAudio(&w, in))

			cmsg, err := c.DecodeClient(w.op, w.data)
			require.NoError(t, err)
			assert.Equal(t, AudioMessage{Frame: in}, cmsg)

			smsg, err := c.DecodeServer(w.op, w.data)
			require.NoError(t, err)
			assert.Equal(t, AudioMessage{Frame: in}, smsg)

			assert.ErrorIs(t, c.WriteAudio(&w, sipstage.AudioFrame{Format: "opus"}), ErrUnknownFormat)
		})
	}
}

func TestCommandRoundTrip(t *testing.T) {
	speechCfg := audio.DefaultSpeechConfig()
	cmds := []Command{
		&OpenSessionCmd{CommandHeader: CommandHeader{ID: "1"}, Options: sipstage.SessionOptions{Audio: sipstage.AudioPCM16k}},
		&ResumeSessionCmd{CommandHeader: CommandHeader{ID: "2"}, SessionID: "s_1", AfterSeq: 42},
		&CloseSessionCmd{CommandHeader: CommandHeader{ID: "3"}},
		&ReserveNumberCmd{CommandHeader: CommandHeader{ID: "4"}, Request: sipstage.ReserveRequest{Number: "9001", MaxCalls: 2}},
		&ReleaseNumberCmd{CommandHeader: CommandHeader{ID: "5"}, Number: "9001"},
		&RegisterCmd{CommandHeader: CommandHeader{ID: "5a"}, Request: sipstage.RegisterRequest{AOR: "sip:1001@pbx.example.com", Proxy: "sip:198.51.100.10:5060", Expires: 60 * time.Second}},
		&UnregisterCmd{CommandHeader: CommandHeader{ID: "5b"}, ID: "r_1"},
		&DialCallCmd{CommandHeader: CommandHeader{ID: "6"}, Request: sipstage.DialRequest{Target: "sip:100@example.com"}},
		&RingCallCmd{CommandHeader: CommandHeader{ID: "7", CallID: "c_1"}, Headers: []sipstage.Header{{Name: "X-A", Value: "1"}}},
		&EarlyMediaCallCmd{CommandHeader: CommandHeader{ID: "8", CallID: "c_1"}},
		&AnswerCallCmd{CommandHeader: CommandHeader{ID: "9", CallID: "c_1"}},
		&RejectCallCmd{CommandHeader: CommandHeader{ID: "10", CallID: "c_1"}, Code: 486, Reason: "Busy"},
		&IgnoreCallCmd{CommandHeader: CommandHeader{ID: "10a", CallID: "c_1"}},
		&ChallengeCallCmd{CommandHeader: CommandHeader{ID: "10b", CallID: "c_1"}, Request: sipstage.ChallengeRequest{Code: 407, Realm: "example.com"}},
		&HoldCallCmd{CommandHeader: CommandHeader{ID: "10c", CallID: "c_1"}},
		&UnholdCallCmd{CommandHeader: CommandHeader{ID: "10d", CallID: "c_1"}},
		&ReferCallCmd{CommandHeader: CommandHeader{ID: "10e", CallID: "c_1"}, Request: sipstage.ReferRequest{ReferTo: "sip:agent@example.com"}},
		&RequestCallCmd{CommandHeader: CommandHeader{ID: "10f", CallID: "c_1"}, Request: sipstage.SIPRequest{Method: "MESSAGE", ContentType: "text/plain", Body: "hi"}},
		&RespondCallCmd{CommandHeader: CommandHeader{ID: "10g", CallID: "c_1"}, Request: sipstage.SIPRespondRequest{RequestID: "req_1", Code: 200, Reason: "OK"}},
		&HangupCallCmd{CommandHeader: CommandHeader{ID: "11", CallID: "c_1"}},
		&MarkMediaCmd{CommandHeader: CommandHeader{ID: "12", CallID: "c_1"}, Name: "m1"},
		&ClearMediaCmd{CommandHeader: CommandHeader{ID: "13", CallID: "c_1"}},
		&PlayMediaCmd{CommandHeader: CommandHeader{ID: "14", CallID: "c_1"}, Request: sipstage.PlayRequest{AssetID: "a_1", Loop: true}},
		&DetectSpeechCmd{CommandHeader: CommandHeader{ID: "15", CallID: "c_1"}, Config: &speechCfg},
		&StartRecordingCmd{CommandHeader: CommandHeader{ID: "16", CallID: "c_1"}, Request: sipstage.RecordRequest{Retention: time.Hour}},
		&StopRecordingCmd{CommandHeader: CommandHeader{ID: "17", CallID: "c_1"}},
		&SendDTMFCmd{CommandHeader: CommandHeader{ID: "18", CallID: "c_1"}, Request: sipstage.DTMFRequest{Digits: "123#"}},
	}
	for _, c := range allCodecs() {
		t.Run(c.Subprotocol(), func(t *testing.T) {
			var w captureWriter
			for _, in := range cmds {
				require.NoError(t, c.WriteCommand(&w, in), in.CommandName())
				got, err := c.DecodeClient(w.op, w.data)
				require.NoError(t, err, in.CommandName())
				assert.Equal(t, in, got, in.CommandName())
			}
		})
	}
}

func TestEventAckErrorRoundTrip(t *testing.T) {
	ev := &sipstage.CallEnded{
		EventHeader: sipstage.EventHeader{Seq: 9, At: 2 * time.Second, CallID: "c_1"},
		Cause:       sipstage.CauseRemoteHangup,
		Duration:    time.Second,
		Stats:       sipstage.RTPStats{RxPackets: 50},
	}
	for _, c := range allCodecs() {
		t.Run(c.Subprotocol(), func(t *testing.T) {
			var w captureWriter
			require.NoError(t, c.WriteEvent(&w, ev))
			msg, err := c.DecodeServer(w.op, w.data)
			require.NoError(t, err)
			assert.Equal(t, EventMessage{Event: ev}, msg)

			require.NoError(t, c.WriteAck(&w, "7", SessionInfo{SessionID: "s_1"}))
			msg, err = c.DecodeServer(w.op, w.data)
			require.NoError(t, err)
			ack, ok := msg.(AckMessage)
			require.True(t, ok)
			assert.Equal(t, "7", ack.ID)
			var info SessionInfo
			require.NoError(t, ack.DecodeResult(&info))
			assert.Equal(t, "s_1", info.SessionID)

			require.NoError(t, c.WriteError(&w, "8", sipstage.ErrNumberInUse))
			msg, err = c.DecodeServer(w.op, w.data)
			require.NoError(t, err)
			em, ok := msg.(ErrorMessage)
			require.True(t, ok)
			assert.Equal(t, "8", em.ID)
			assert.ErrorIs(t, em.Err(), sipstage.ErrNumberInUse)
		})
	}
}

func TestKindDependsOnFields(t *testing.T) {
	c := NewBinaryV1()
	var w captureWriter
	for _, e := range []sipstage.Event{
		&sipstage.SIPMessage{Direction: "tx", Message: "BYE"},
		&sipstage.MediaSpeech{Start: true},
		&sipstage.MediaFirstPacket{Direction: "tx"},
	} {
		require.NoError(t, c.WriteEvent(&w, e))
		msg, err := c.DecodeServer(w.op, w.data)
		require.NoError(t, err)
		got := msg.(EventMessage).Event
		assert.Equal(t, e.Kind(), got.Kind())
		assert.Equal(t, e, got)
	}
}

func TestBinaryFrameValidation(t *testing.T) {
	c := NewBinaryV1()
	_, err := c.DecodeClient(OpcodeText, []byte("{}"))
	assert.ErrorIs(t, err, ErrUnexpectedOp)
	_, err = c.DecodeServer(OpcodeBinary, []byte{'S', 'P'})
	assert.ErrorIs(t, err, ErrShortFrame)
	_, err = c.DecodeServer(OpcodeBinary, []byte{'V', 'C', 1, 0, 0, 0, 0, 0})
	assert.ErrorIs(t, err, ErrBadMagic)
	_, err = c.DecodeServer(OpcodeBinary, []byte{'S', 'P', 1, 0, 0, 0, 0, 5, 1})
	assert.ErrorIs(t, err, ErrSizeMismatch)
	_, err = c.DecodeServer(OpcodeBinary, []byte{'S', 'P', 0x01, 0x00, 0, 0, 0, 4, 1, 2, 3, 4})
	assert.ErrorIs(t, err, ErrShortAudio)
	_, err = c.DecodeServer(OpcodeBinary, []byte{'S', 'P', 0x01, 0x01, 0, 0, 0, 0})
	assert.ErrorIs(t, err, ErrBadEncoding)
}

func TestJSONValidation(t *testing.T) {
	c := NewJSONV1()
	_, err := c.DecodeClient(OpcodeBinary, []byte("{}"))
	assert.ErrorIs(t, err, ErrUnexpectedOp)
	_, err = c.DecodeClient(OpcodeText, []byte(`{"type":"nope"}`))
	assert.ErrorIs(t, err, ErrUnknownCommand)
	_, err = c.DecodeClient(OpcodeText, []byte(`{"type":"call.reject","params":{"code":"x"}}`))
	assert.ErrorIs(t, err, sipstage.ErrInvalidArgument)
	_, err = c.DecodeClient(OpcodeText, []byte(`{"type":"media.audio","format":"opus","data":""}`))
	assert.ErrorIs(t, err, ErrUnknownFormat)
	_, err = c.DecodeClient(OpcodeText, []byte(`{"type":"media.audio","format":"pcm8k","data":"!!!"}`))
	assert.ErrorIs(t, err, sipstage.ErrInvalidArgument)
	_, err = c.DecodeServer(OpcodeText, []byte(`{"type":"nope"}`))
	assert.Error(t, err)
}

func TestMarshalEventJSON(t *testing.T) {
	in := &sipstage.CallEnded{
		EventHeader: sipstage.EventHeader{Seq: 9, At: 2 * time.Second, CallID: "c_1"},
		Cause:       sipstage.CauseRemoteHangup,
	}
	raw, err := MarshalEventJSON(in)
	require.NoError(t, err)
	var generic map[string]any
	require.NoError(t, json.Unmarshal(raw, &generic))
	assert.Equal(t, "call.ended", generic["type"])
	assert.InDelta(t, 2e9, generic["ts_ns"], 0)

	got, err := UnmarshalEventJSON(raw)
	require.NoError(t, err)
	assert.Equal(t, in, got)

	_, err = UnmarshalEventJSON([]byte(`{"type":"unknown.event"}`))
	assert.Error(t, err)
}

func FuzzDecode(f *testing.F) {
	var w captureWriter
	bin, js := NewBinaryV1(), NewJSONV1()
	_ = bin.WriteAudio(&w, sipstage.AudioFrame{Format: sipstage.AudioPCM8k, Data: []byte{1, 2}})
	f.Add(w.data)
	_ = bin.WriteEvent(&w, &sipstage.CallEnded{EventHeader: sipstage.EventHeader{Seq: 1}})
	f.Add(w.data)
	_ = js.WriteAudio(&w, sipstage.AudioFrame{Format: sipstage.AudioPCM8k, Data: []byte{1, 2}})
	f.Add(w.data)
	_ = js.WriteCommand(&w, &RejectCallCmd{CommandHeader: CommandHeader{ID: "1"}, Code: 486})
	f.Add(w.data)
	f.Add([]byte("SP"))

	f.Fuzz(func(t *testing.T, b []byte) {
		if msg, err := bin.DecodeClient(OpcodeBinary, b); err == nil {
			if am, ok := msg.(AudioMessage); ok {
				var out captureWriter
				require.NoError(t, bin.WriteAudio(&out, am.Frame))
				assert.Equal(t, b, out.data)
			}
		}
		_, _ = bin.DecodeServer(OpcodeBinary, b)
		_, _ = js.DecodeClient(OpcodeText, b)
		_, _ = js.DecodeServer(OpcodeText, b)
	})
}

type discardWriter struct{}

func (discardWriter) Write(Packet) error { return nil }

func BenchmarkCodecWriteAudio(b *testing.B) {
	frames := []struct {
		name  string
		frame sipstage.AudioFrame
	}{
		{"PCMA_160B", sipstage.AudioFrame{At: 1500 * time.Millisecond, RTPTimestamp: 160, Seq: 7, Format: sipstage.AudioPCMA, Data: make([]byte, 160)}},
		{"PCM8k_320B", sipstage.AudioFrame{At: 1500 * time.Millisecond, RTPTimestamp: 160, Seq: 7, Format: sipstage.AudioPCM8k, Data: make([]byte, 320)}},
		{"PCM16k_640B", sipstage.AudioFrame{At: 1500 * time.Millisecond, RTPTimestamp: 320, Seq: 7, Format: sipstage.AudioPCM16k, Data: make([]byte, 640)}},
	}
	for _, c := range allCodecs() {
		for _, tc := range frames {
			b.Run(c.Subprotocol()+"/"+tc.name, func(b *testing.B) {
				var w captureWriter
				_ = c.WriteAudio(&w, tc.frame)
				b.ReportAllocs()
				b.ResetTimer()
				for range b.N {
					if err := c.WriteAudio(discardWriter{}, tc.frame); err != nil {
						b.Fatal(err)
					}
				}
				b.ReportMetric(float64(len(w.data)), "wire_B")
			})
		}
	}
}

func BenchmarkCodecDecodeAudio(b *testing.B) {
	frames := []struct {
		name  string
		frame sipstage.AudioFrame
	}{
		{"PCMA_160B", sipstage.AudioFrame{At: 1500 * time.Millisecond, RTPTimestamp: 160, Seq: 7, Format: sipstage.AudioPCMA, Data: make([]byte, 160)}},
		{"PCM8k_320B", sipstage.AudioFrame{At: 1500 * time.Millisecond, RTPTimestamp: 160, Seq: 7, Format: sipstage.AudioPCM8k, Data: make([]byte, 320)}},
		{"PCM16k_640B", sipstage.AudioFrame{At: 1500 * time.Millisecond, RTPTimestamp: 320, Seq: 7, Format: sipstage.AudioPCM16k, Data: make([]byte, 640)}},
	}
	for _, c := range allCodecs() {
		for _, tc := range frames {
			b.Run(c.Subprotocol()+"/"+tc.name, func(b *testing.B) {
				var w captureWriter
				require.NoError(b, c.WriteAudio(&w, tc.frame))
				b.ReportAllocs()
				b.ResetTimer()
				for range b.N {
					if _, err := c.DecodeClient(w.op, w.data); err != nil {
						b.Fatal(err)
					}
				}
				b.ReportMetric(float64(len(w.data)), "wire_B")
			})
		}
	}
}

func BenchmarkCodecEvent(b *testing.B) {
	ev := &sipstage.CallEnded{
		EventHeader: sipstage.EventHeader{Seq: 9, At: 2 * time.Second, CallID: "c_1"},
		Cause:       sipstage.CauseRemoteHangup,
		Duration:    time.Second,
		Stats:       sipstage.RTPStats{RxPackets: 50, TxPackets: 50, RxJitterMs: 1.5},
	}
	for _, c := range allCodecs() {
		var w captureWriter
		require.NoError(b, c.WriteEvent(&w, ev))
		b.Run("Write/"+c.Subprotocol(), func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				if err := c.WriteEvent(discardWriter{}, ev); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportMetric(float64(len(w.data)), "wire_B")
		})
		b.Run("Decode/"+c.Subprotocol(), func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				if _, err := c.DecodeServer(w.op, w.data); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkCodecCommand(b *testing.B) {
	cmd := &MarkMediaCmd{CommandHeader: CommandHeader{ID: "42", CallID: "c_1"}, Name: "prompt_done"}
	for _, c := range allCodecs() {
		var w captureWriter
		require.NoError(b, c.WriteCommand(&w, cmd))
		b.Run("Write/"+c.Subprotocol(), func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				if err := c.WriteCommand(discardWriter{}, cmd); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportMetric(float64(len(w.data)), "wire_B")
		})
		b.Run("Decode/"+c.Subprotocol(), func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				if _, err := c.DecodeClient(w.op, w.data); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
