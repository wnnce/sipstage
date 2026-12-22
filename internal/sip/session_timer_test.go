package sip

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/emiago/sipgo/sip"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wnnce/sipstage/pkg/sipstage"
)

func TestParseAndNegotiateSessionTimers(t *testing.T) {
	iv, ref, ok := parseSessionExpires(sip.NewHeader("Session-Expires", "1800;refresher=uac"))
	require.True(t, ok)
	assert.Equal(t, 30*time.Minute, iv)
	assert.Equal(t, "uac", ref)

	iv, ref, ok = parseSessionExpires(sip.NewHeader("Session-Expires", "120"))
	require.True(t, ok)
	assert.Equal(t, 2*time.Minute, iv)
	assert.Equal(t, "", ref)

	_, _, ok = parseSessionExpires(sip.NewHeader("Session-Expires", "0"))
	assert.False(t, ok)

	// UAS rejects Session-Expires below Min-SE with tooSmallMinSE (422).
	req := sip.NewRequest(sip.INVITE, sip.Uri{Scheme: "sip", User: "100", Host: "example.com"})
	req.AppendHeader(sip.NewHeader("Supported", "timer"))
	req.AppendHeader(sip.NewHeader("Session-Expires", "30"))
	spec, tooSmall := negotiateUAS(req, Config{MinSE: 90 * time.Second})
	assert.False(t, spec.active())
	assert.Equal(t, 90*time.Second, tooSmall)

	// UAS honors refresher=uac when peer supports timer and sets Require: timer.
	req2 := sip.NewRequest(sip.INVITE, sip.Uri{Scheme: "sip", User: "100", Host: "example.com"})
	req2.AppendHeader(sip.NewHeader("Supported", "timer"))
	req2.AppendHeader(sip.NewHeader("Session-Expires", "300;refresher=uac"))
	spec, tooSmall = negotiateUAS(req2, Config{})
	assert.Zero(t, tooSmall)
	assert.Equal(t, 5*time.Minute, spec.interval)
	assert.Equal(t, "uac", spec.refresher)
	assert.True(t, spec.requireTimer)
	assert.Equal(t, "300;refresher=uac", spec.headerValue())

	// UAS forces refresher=uas when peer lacks Supported: timer.
	req3 := sip.NewRequest(sip.INVITE, sip.Uri{Scheme: "sip", User: "100", Host: "example.com"})
	req3.AppendHeader(sip.NewHeader("Session-Expires", "180;refresher=uac"))
	spec, tooSmall = negotiateUAS(req3, Config{})
	assert.Zero(t, tooSmall)
	assert.Equal(t, "uas", spec.refresher)
	assert.False(t, spec.requireTimer)

	// Config validation for SessionExpires / MinSE.
	base := TransportConfig{Transport: sipstage.TransportUDP, Listen: "127.0.0.1:0"}
	assert.NoError(t, Config{Transports: []TransportConfig{base}, SessionExpires: 90 * time.Second, MinSE: 90 * time.Second}.Validate())
	assert.Error(t, Config{Transports: []TransportConfig{base}, SessionExpires: 60 * time.Second, MinSE: 90 * time.Second}.Validate())
	assert.Error(t, Config{Transports: []TransportConfig{base}, SessionExpires: 500 * time.Millisecond}.Validate())
	assert.Error(t, Config{Transports: []TransportConfig{base}, MinSE: -time.Second}.Validate())
}

func TestSessionTimerLocalRefresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		var refreshes atomic.Int32
		var expired atomic.Int32

		st := startSessionTimer(ctx, 30*time.Minute, true, slog.New(slog.DiscardHandler),
			func(_ context.Context, iv time.Duration) (time.Duration, bool, error) {
				refreshes.Add(1)
				return iv, true, nil
			},
			func(context.Context) { expired.Add(1) },
		)

		time.Sleep(14 * time.Minute)
		synctest.Wait()
		assert.Equal(t, int32(0), refreshes.Load())

		time.Sleep(2 * time.Minute)
		synctest.Wait()
		assert.Equal(t, int32(1), refreshes.Load())

		time.Sleep(15 * time.Minute)
		synctest.Wait()
		assert.Equal(t, int32(2), refreshes.Load())
		assert.Equal(t, int32(0), expired.Load())

		cancel()
		<-st.done
	})
}

func TestSessionTimerRemoteExpiryAndReset(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var expired atomic.Int32

		st := startSessionTimer(ctx, 10*time.Minute, false, slog.New(slog.DiscardHandler),
			nil,
			func(context.Context) { expired.Add(1) },
		)

		// Remote refreshes at 8m -> resets full 10m window.
		time.Sleep(8 * time.Minute)
		synctest.Wait()
		assert.Equal(t, int32(0), expired.Load())
		st.reset(10*time.Minute, false)
		synctest.Wait()

		// Still alive 8m later (16m total).
		time.Sleep(8 * time.Minute)
		synctest.Wait()
		assert.Equal(t, int32(0), expired.Load())

		// No further refresh -> expires 2m later.
		time.Sleep(3 * time.Minute)
		synctest.Wait()
		assert.Equal(t, int32(1), expired.Load())
		<-st.done
	})
}

func TestSessionTimerRefreshFailureExpires(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var expired atomic.Int32

		st := startSessionTimer(ctx, 2*time.Minute, true, slog.New(slog.DiscardHandler),
			func(context.Context, time.Duration) (time.Duration, bool, error) {
				return 0, false, errors.New("481 Call Does Not Exist")
			},
			func(context.Context) { expired.Add(1) },
		)

		time.Sleep(61 * time.Second)
		synctest.Wait()
		assert.Equal(t, int32(1), expired.Load())
		<-st.done
	})
}
