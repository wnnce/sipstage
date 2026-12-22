package sip

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/emiago/sipgo/sip"

	"github.com/wnnce/sipstage/pkg/sipstage"
)

// defaultMinSE is the RFC 4028 §4 default minimum session expiration (90 s).
const defaultMinSE = 90 * time.Second

// sessionTimerSpec is the negotiated RFC 4028 timer for a dialog.
type sessionTimerSpec struct {
	interval     time.Duration
	refresher    string // "uac" or "uas"
	requireTimer bool   // include Require: timer in 200 OK
}

func (s sessionTimerSpec) active() bool { return s.interval > 0 }

func (s sessionTimerSpec) headerValue() string {
	secs := durationSeconds(s.interval)
	if s.refresher == "" {
		return strconv.FormatUint(uint64(secs), 10)
	}
	return fmt.Sprintf("%d;refresher=%s", secs, s.refresher)
}

func effectiveMinSE(cfg Config) time.Duration {
	if cfg.MinSE > 0 {
		return cfg.MinSE
	}
	if cfg.SessionExpires > 0 && cfg.SessionExpires < defaultMinSE {
		return cfg.SessionExpires
	}
	return defaultMinSE
}

// parseSessionExpires parses a SIP Session-Expires header value such as
// "1800;refresher=uac" or "90".
func parseSessionExpires(h sip.Header) (interval time.Duration, refresher string, ok bool) {
	if h == nil {
		return 0, "", false
	}
	parts := strings.Split(h.Value(), ";")
	secs, err := strconv.ParseUint(strings.TrimSpace(parts[0]), 10, 32)
	if err != nil || secs == 0 {
		return 0, "", false
	}
	for _, p := range parts[1:] {
		k, v, hasEq := strings.Cut(strings.TrimSpace(p), "=")
		if hasEq && strings.EqualFold(strings.TrimSpace(k), "refresher") {
			v = strings.ToLower(strings.TrimSpace(v))
			if v == "uac" || v == "uas" {
				refresher = v
			}
		}
	}
	return time.Duration(secs) * time.Second, refresher, true
}

func supportsToken(msg interface{ GetHeaders(string) []sip.Header }, headerName, token string) bool {
	for _, h := range msg.GetHeaders(headerName) {
		for part := range strings.SplitSeq(h.Value(), ",") {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				return true
			}
		}
	}
	return false
}

func allowUpdate(msg interface{ GetHeaders(string) []sip.Header }) bool {
	return supportsToken(msg, "Allow", "UPDATE")
}

// negotiateUAS negotiates RFC 4028 session timers for an inbound INVITE or
// refresh request. If the offered Session-Expires is below the local Min-SE,
// tooSmallMinSE is non-zero and the caller must reply 422 with Min-SE.
func negotiateUAS(req *sip.Request, cfg Config) (spec sessionTimerSpec, tooSmallMinSE time.Duration) {
	minSE := effectiveMinSE(cfg)
	peerSupportsTimer := supportsToken(req, "Supported", "timer") || supportsToken(req, "Require", "timer")
	if reqMin := parseHeaderSeconds(req.GetHeader("Min-SE")); reqMin > 0 {
		if d := time.Duration(reqMin) * time.Second; d > minSE {
			minSE = d
		}
	}

	if se, refresher, ok := parseSessionExpires(req.GetHeader("Session-Expires")); ok {
		if se < minSE {
			return sessionTimerSpec{}, minSE
		}
		// RFC 4028 §9: when UAC does not support timer, UAS must be refresher.
		// When UAC does not specify a refresher, UAS selects itself ("uas").
		if refresher == "" || !peerSupportsTimer {
			refresher = "uas"
		}
		return sessionTimerSpec{
			interval:     se,
			refresher:    refresher,
			requireTimer: peerSupportsTimer && refresher == "uac",
		}, 0
	}

	if cfg.SessionExpires > 0 {
		interval := max(cfg.SessionExpires, minSE)
		return sessionTimerSpec{
			interval:     interval,
			refresher:    "uas",
			requireTimer: false,
		}, 0
	}
	return sessionTimerSpec{}, 0
}

// negotiateUAC reads the negotiated Session-Expires from a 2xx response.
// Returns an inactive spec if the peer did not negotiate RFC 4028.
func negotiateUAC(res *sip.Response) sessionTimerSpec {
	se, refresher, ok := parseSessionExpires(res.GetHeader("Session-Expires"))
	if !ok {
		return sessionTimerSpec{}
	}
	if refresher == "" {
		refresher = "uac"
	}
	return sessionTimerSpec{interval: se, refresher: refresher}
}

func appendTimerResponseHeaders(res *sip.Response, spec sessionTimerSpec) {
	if !spec.active() {
		return
	}
	if res.GetHeader("Session-Expires") == nil {
		res.AppendHeader(sip.NewHeader("Session-Expires", spec.headerValue()))
	}
	if spec.requireTimer && res.GetHeader("Require") == nil {
		res.AppendHeader(sip.NewHeader("Require", "timer"))
	}
}

func appendTimerHeaders(headers []sip.Header, spec sessionTimerSpec) []sip.Header {
	if !spec.active() {
		return headers
	}
	hasSE, hasReq := false, false
	for _, h := range headers {
		switch strings.ToLower(h.Name()) {
		case "session-expires":
			hasSE = true
		case "require":
			hasReq = true
		}
	}
	if !hasSE {
		headers = append(headers, sip.NewHeader("Session-Expires", spec.headerValue()))
	}
	if spec.requireTimer && !hasReq {
		headers = append(headers, sip.NewHeader("Require", "timer"))
	}
	return headers
}

type timerUpdate struct {
	interval     time.Duration
	localRefresh bool
}

// sessionTimer enforces RFC 4028 refresh and expiry for one established dialog.
// Its lifetime is bound to ctx (the dialog's context).
type sessionTimer struct {
	ctx       context.Context
	log       *slog.Logger
	updates   chan timerUpdate
	doRefresh func(ctx context.Context, interval time.Duration) (nextInterval time.Duration, nextLocalRefresh bool, err error)
	doExpire  func(ctx context.Context)

	doneOnce sync.Once
	done     chan struct{}
}

func startSessionTimer(
	ctx context.Context,
	interval time.Duration,
	localRefresh bool,
	log *slog.Logger,
	doRefresh func(ctx context.Context, interval time.Duration) (time.Duration, bool, error),
	doExpire func(ctx context.Context),
) *sessionTimer {
	st := &sessionTimer{
		ctx:       ctx,
		log:       log,
		updates:   make(chan timerUpdate, 1),
		doRefresh: doRefresh,
		doExpire:  doExpire,
		done:      make(chan struct{}),
	}
	go st.run(interval, localRefresh)
	return st
}

// reset updates the active timer after a peer-initiated refresh (re-INVITE or UPDATE).
func (st *sessionTimer) reset(interval time.Duration, localRefresh bool) {
	if st == nil || interval <= 0 {
		return
	}
	upd := timerUpdate{interval: interval, localRefresh: localRefresh}
	// Replace any unread update so callers never block.
	for {
		select {
		case st.updates <- upd:
			return
		default:
			select {
			case <-st.updates:
			default:
			}
		}
	}
}

func (st *sessionTimer) run(interval time.Duration, localRefresh bool) {
	defer st.doneOnce.Do(func() { close(st.done) })

	nextDelay := func(iv time.Duration, local bool) time.Duration {
		if local {
			return max(iv/2, 100*time.Millisecond)
		}
		return iv
	}
	timer := time.NewTimer(nextDelay(interval, localRefresh))
	defer timer.Stop()

	for {
		select {
		case <-st.ctx.Done():
			return
		case upd := <-st.updates:
			interval = upd.interval
			localRefresh = upd.localRefresh
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(nextDelay(interval, localRefresh))
		case <-timer.C:
			if !localRefresh {
				if st.log != nil {
					st.log.InfoContext(st.ctx, "session timer expired without remote refresh", "interval", interval)
				}
				st.expire()
				return
			}
			// Refresh before expiry (RFC 4028 §10 recommends interval/2; allow up to remaining interval/2).
			refreshTimeout := max(interval/2, time.Second)
			rctx, cancel := context.WithTimeout(st.ctx, refreshTimeout)
			nextIV, nextLocal, err := st.doRefresh(rctx, interval)
			cancel()
			if err != nil {
				if st.ctx.Err() != nil {
					return
				}
				if st.log != nil {
					st.log.WarnContext(st.ctx, "session timer refresh failed, ending dialog", "err", err)
				}
				st.expire()
				return
			}
			if nextIV > 0 {
				interval = nextIV
				localRefresh = nextLocal
			}
			timer.Reset(nextDelay(interval, localRefresh))
		}
	}
}

func (st *sessionTimer) expire() {
	if st.doExpire == nil {
		return
	}
	expCtx, cancel := context.WithTimeout(context.WithoutCancel(st.ctx), unregisterTimeout)
	defer cancel()
	st.doExpire(expCtx)
}

// sendSessionRefresh sends an in-dialog RFC 4028 refresh (empty UPDATE when
// supported, otherwise re-INVITE with localSDP). Honors 422 Min-SE once.
func sendSessionRefresh(
	ctx context.Context,
	dlg dialogSender,
	target sip.Uri,
	role string,
	interval time.Duration,
	minSE time.Duration,
	useUpdate bool,
	localSDP func() []byte,
) (time.Duration, bool, error) {
	attempt := func(iv time.Duration) (*sip.Response, error) {
		hdrs := []sipstage.Header{
			{Name: "Supported", Value: "timer"},
			{Name: "Session-Expires", Value: fmt.Sprintf("%d;refresher=%s", durationSeconds(iv), role)},
			{Name: "Min-SE", Value: strconv.FormatUint(uint64(durationSeconds(minSE)), 10)},
		}
		var sdp []byte
		if !useUpdate && localSDP != nil {
			sdp = localSDP()
		}
		if useUpdate || len(sdp) == 0 {
			req := sip.NewRequest(sip.UPDATE, *target.Clone())
			for _, h := range toHeaders(hdrs) {
				req.AppendHeader(h)
			}
			return dlg.Do(ctx, req)
		}
		req := sip.NewRequest(sip.INVITE, *target.Clone())
		req.AppendHeader(sip.NewHeader("Content-Type", "application/sdp"))
		for _, h := range toHeaders(hdrs) {
			req.AppendHeader(h)
		}
		req.SetBody(sdp)
		res, err := dlg.Do(ctx, req)
		if err != nil {
			return nil, err
		}
		if res.IsSuccess() {
			ack := sip.NewRequest(sip.ACK, *target.Clone())
			if cseq := req.CSeq(); cseq != nil {
				ack.AppendHeader(&sip.CSeqHeader{SeqNo: cseq.SeqNo, MethodName: sip.ACK})
			}
			if err := dlg.WriteRequest(ack); err != nil {
				return nil, fmt.Errorf("sip: refresh ack: %w", err)
			}
		}
		return res, nil
	}

	res, err := attempt(interval)
	if err != nil {
		return 0, false, fmt.Errorf("sip: session refresh: %w", err)
	}
	if res.StatusCode == 422 {
		if minSec := parseHeaderSeconds(res.GetHeader("Min-SE")); minSec > 0 {
			if bumped := time.Duration(minSec) * time.Second; bumped > interval {
				interval = bumped
				if bumped > minSE {
					minSE = bumped
				}
				res, err = attempt(interval)
				if err != nil {
					return 0, false, fmt.Errorf("sip: session refresh retry: %w", err)
				}
			}
		}
	}
	if !res.IsSuccess() {
		return 0, false, fmt.Errorf("sip: session refresh rejected with %d %s", res.StatusCode, res.Reason)
	}
	if se, refresher, ok := parseSessionExpires(res.GetHeader("Session-Expires")); ok {
		if refresher == "" {
			refresher = role
		}
		return se, refresher == role, nil
	}
	return interval, true, nil
}
