package engine

import (
	"context"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wnnce/sipstage/pkg/sipstage"
)

// answeredCall reserves a number, delivers an INVITE to it and answers.
func answeredCall(t *testing.T, e *Engine) (*Session, *Call, <-chan []sipstage.Event) {
	t.Helper()
	s, err := e.Open(t.Context(), everyNumber, sipstage.SessionOptions{})
	require.NoError(t, err)
	events := collect(s)
	r, err := s.Reserve(t.Context(), sipstage.ReserveRequest{})
	require.NoError(t, err)
	dial(e, r.Number)
	synctest.Wait()
	c := onlyCall(t, s)
	require.NoError(t, c.Answer(t.Context()))
	return s, c, events
}

// A consumer that stops reading loses the oldest downlink frames, not the
// newest, and the loss is counted in the call's statistics.
func TestDownlinkDropsOldestFrame(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, media := testEngine(t, func(c *Config) { c.Calls.FrameBuffer = 2 })
		s, c, events := answeredCall(t, e)

		onFrame := media.medias[0].opts.OnFrame
		for seq := range uint16(5) {
			onFrame(sipstage.AudioFrame{Seq: seq + 1, Format: sipstage.AudioPCM8k})
		}
		var got []uint16
		for range 2 {
			got = append(got, (<-c.Audio()).Seq)
		}
		assert.Equal(t, []uint16{4, 5}, got)

		require.NoError(t, c.Hangup(t.Context()))
		<-c.Done()
		_, open := <-c.Audio()
		assert.False(t, open, "the frame channel closes when the call ends")

		require.NoError(t, s.Close())
		all := <-events
		ended := all[len(all)-2].(*sipstage.CallEnded)
		assert.Equal(t, uint64(3), ended.Stats.Dropped)
	})
}

// Media operations need media: refused before the answer, applied once
// answered, and refused as ended after the call is over.
func TestMediaOperationsFollowCallState(t *testing.T) {
	ops := map[string]func(context.Context, *Call) error{
		"send audio": func(ctx context.Context, c *Call) error {
			return c.SendAudio(ctx, sipstage.AudioFrame{Format: sipstage.AudioPCM8k})
		},
		"mark":        func(ctx context.Context, c *Call) error { return c.Mark(ctx, "m1") },
		"clear audio": func(ctx context.Context, c *Call) error { return c.ClearAudio(ctx) },
	}
	states := []struct {
		name  string
		setup func(t *testing.T, e *Engine) *Call
		want  error
	}{
		{"incoming", func(t *testing.T, e *Engine) *Call {
			s, err := e.Open(t.Context(), everyNumber, sipstage.SessionOptions{})
			require.NoError(t, err)
			r, err := s.Reserve(t.Context(), sipstage.ReserveRequest{})
			require.NoError(t, err)
			dial(e, r.Number)
			synctest.Wait()
			return onlyCall(t, s)
		}, sipstage.ErrInvalidState},
		{"answered", func(t *testing.T, e *Engine) *Call {
			_, c, _ := answeredCall(t, e)
			return c
		}, nil},
		{"ended", func(t *testing.T, e *Engine) *Call {
			_, c, _ := answeredCall(t, e)
			require.NoError(t, c.Hangup(t.Context()))
			<-c.Done()
			return c
		}, sipstage.ErrCallEnded},
	}
	for _, st := range states {
		for name, run := range ops {
			t.Run(st.name+"/"+name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					e, _ := testEngine(t, nil)
					c := st.setup(t, e)
					if st.want == nil {
						assert.NoError(t, run(t.Context(), c))
					} else {
						assert.ErrorIs(t, run(t.Context(), c), st.want)
					}
				})
			})
		}
	}
}

// Once answered, the operations reach the call's media.
func TestMediaOperationsReachMedia(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, media := testEngine(t, nil)
		_, c, _ := answeredCall(t, e)
		require.NoError(t, c.SendAudio(t.Context(), sipstage.AudioFrame{Format: sipstage.AudioPCM8k}))
		require.NoError(t, c.Mark(t.Context(), "m1"))
		require.NoError(t, c.ClearAudio(t.Context()))

		m := media.medias[0]
		m.mu.Lock()
		defer m.mu.Unlock()
		assert.Equal(t, 1, m.sent)
		assert.Equal(t, []string{"m1"}, m.marks)
		assert.Equal(t, 1, m.cleared)
	})
}

// A 200 OK that crosses the CANCEL of a call given up is acknowledged and
// hung up, so the remote does not keep a dialog nobody owns.
func TestLateAnswerIsHungUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, _, dialer := testEngineWithDialer(t, nil)
		dialer.ignoreCancel = true
		s, events := openDialSession(t, e)

		call, err := s.Dial(t.Context(), sipstage.DialRequest{Target: "sip:echo-test@198.51.100.187:5060"})
		require.NoError(t, err)
		d := dialer.last()
		require.NoError(t, call.Hangup(t.Context()))
		d.steps <- 200
		<-call.Done()
		synctest.Wait()

		_, acked, byes, _ := d.snapshot()
		assert.True(t, acked)
		assert.Equal(t, 1, byes)
		assert.NotEqual(t, sipstage.StateAnswered, call.State())

		require.NoError(t, s.Close())
		got := <-events
		assert.Equal(t, []string{sipstage.KindCallDialing, sipstage.KindCallEnded}, kinds(got))
		assert.Equal(t, sipstage.CauseLocalHangup, got[1].(*sipstage.CallEnded).Cause)
	})
}

func TestConfigValidation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*Config)
	}{
		{"prefix not digits", func(c *Config) { c.Numbers.Prefix = "9a" }},
		{"too few digits", func(c *Config) { c.Numbers.Digits = 5 }},
		{"too many digits", func(c *Config) { c.Numbers.Digits = 16 }},
		{"zero default ttl", func(c *Config) { c.Numbers.DefaultTTL = 0 }},
		{"max ttl below default", func(c *Config) { c.Numbers.MaxTTL = time.Second }},
		{"no active numbers", func(c *Config) { c.Numbers.MaxActive = 0 }},
		{"zero max duration", func(c *Config) { c.Calls.MaxDuration = 0 }},
		{"zero media timeout", func(c *Config) { c.Calls.MediaTimeout = 0 }},
		{"zero rtcp interval", func(c *Config) { c.Calls.RTCPInterval = 0 }},
		{"small event buffer", func(c *Config) { c.Calls.EventBuffer = 15 }},
		{"no frame buffer", func(c *Config) { c.Calls.FrameBuffer = 0 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Config{Numbers: DefaultNumbersConfig(), Calls: DefaultCallsConfig()}
			tc.mutate(&cfg)
			e, err := New(t.Context(), cfg, Deps{Media: &fakeMediaFactory{}, Logger: slog.New(slog.DiscardHandler)})
			if e != nil {
				e.Close()
			}
			assert.Error(t, err)
		})
	}
	t.Run("defaults", func(t *testing.T) {
		assert.NoError(t, DefaultNumbersConfig().Validate())
		assert.NoError(t, DefaultCallsConfig().Validate())
	})
}
