// Command caller is a minimal inbound probe built on sipstage: it calls a
// number at an SBC, reports how the call progressed, plays a prompt once
// answered and reports when the far end started speaking. It is
// an example of a business program and depends only on pkg/.
//
// Embedded platform:  caller -config configs/sipd.yaml -target sip:echo-test@198.51.100.187:5060
// Remote platform:    SIPSTAGE_TOKEN=... caller -remote ws://host:8080/v1/ws -target ...
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/wnnce/sipstage/pkg/audio"
	"github.com/wnnce/sipstage/pkg/client"
	"github.com/wnnce/sipstage/pkg/sipstage"
	"github.com/wnnce/sipstage/pkg/sipstage/local"
)

type options struct {
	config      string
	remote      string
	target      string
	from        string
	timeout     time.Duration
	duration    time.Duration
	prompt      string
	promptDelay time.Duration
	record      bool
	srtp        string
}

func main() {
	var o options
	flag.StringVar(&o.config, "config", "configs/sipd.yaml", "platform config for embedded mode")
	flag.StringVar(&o.remote, "remote", "", "remote platform WebSocket URL; token from SIPSTAGE_TOKEN")
	flag.StringVar(&o.target, "target", "", "SIP URI to call, e.g. sip:echo-test@198.51.100.187:5060 (add ;transport=tcp|tls for TCP or TLS)")
	flag.StringVar(&o.from, "from", "sipstage-probe", "From user part")
	flag.DurationVar(&o.timeout, "timeout", 60*time.Second, "give up if not answered in time")
	flag.DurationVar(&o.duration, "duration", 30*time.Second, "hang up this long after the answer")
	flag.StringVar(&o.prompt, "prompt", "", "mono 8 kHz WAV to play after answering (default: none)")
	flag.DurationVar(&o.promptDelay, "prompt-delay", 500*time.Millisecond, "wait this long after the answer before playing the prompt")
	flag.BoolVar(&o.record, "record", false, "record the call")
	flag.StringVar(&o.srtp, "srtp", "", "off, optional or required (default: the platform's setting for the transport)")
	flag.Parse()

	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	if err := run(o, log); err != nil && !errors.Is(err, context.Canceled) {
		log.Error("caller failed", "err", err)
		os.Exit(1)
	}
}

func run(o options, log *slog.Logger) error {
	if o.target == "" {
		return errors.New("-target is required")
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	var prompt []int16
	if o.prompt != "" {
		var err error
		if prompt, err = audio.ReadMonoWAV8k(o.prompt); err != nil {
			return err
		}
	}
	platform, closePlatform, err := connect(ctx, o, log)
	if err != nil {
		return err
	}
	defer closePlatform()

	s, err := platform.Open(ctx, sipstage.SessionOptions{Audio: sipstage.AudioNone, Labels: map[string]string{"app": "caller"}})
	if err != nil {
		return err
	}
	defer func() { _ = s.Close() }()

	call, err := s.Dial(ctx, sipstage.DialRequest{
		Target: o.target, From: o.from, Timeout: o.timeout, SRTP: sipstage.SRTPMode(o.srtp),
	})
	if err != nil {
		return err
	}
	return follow(ctx, s, call, o, prompt, log)
}

// connect returns an embedded or a remote platform.
func connect(ctx context.Context, o options, log *slog.Logger) (sipstage.Platform, func(), error) {
	if o.remote != "" {
		token := os.Getenv("SIPSTAGE_TOKEN")
		if token == "" {
			return nil, nil, errors.New("SIPSTAGE_TOKEN is required with -remote")
		}
		return client.New(o.remote, token, client.WithLogger(log)), func() {}, nil
	}
	cfg, err := local.LoadConfig(o.config)
	if err != nil {
		return nil, nil, err
	}
	p, err := local.Start(ctx, cfg, log, local.Options{Owner: "caller"})
	if err != nil {
		return nil, nil, err
	}
	return p, p.Close, nil
}

// follow reports the call's events until it ends. Every latency is a
// difference of platform timestamps, so the transport to the platform does
// not distort it.
func follow(ctx context.Context, s sipstage.Session, call sipstage.Call, o options, prompt []int16, log *slog.Logger) error {
	var dialedAt, answeredAt, promptEndAt time.Duration
	for e := range s.Events(ctx, 0) {
		if e.Header().CallID != call.ID() {
			continue
		}
		at := e.Header().At
		switch ev := e.(type) {
		case *sipstage.CallDialing:
			dialedAt = at
			log.Info("dialing", "target", ev.RequestURI, "from", ev.From, "sip_call_id", ev.SIPCallID)
		case *sipstage.CallProgress:
			log.Info("progress", "code", ev.Code, "reason", ev.Reason, "after_dial", at-dialedAt)
		case *sipstage.CallAnswered:
			answeredAt = at
			log.Info("answered", "after_dial", at-dialedAt, "codec", ev.Codec, "srtp", ev.SRTP, "remote_media", ev.RemoteMedia)
			go talk(ctx, call, o, prompt, log)
		case *sipstage.MediaFirstPacket:
			if ev.Direction == "rx" {
				log.Info("first packet from far end", "after_answer", at-answeredAt, "from", ev.Remote)
			}
		case *sipstage.MediaMark:
			promptEndAt = at
			log.Info("prompt finished", "after_answer", at-answeredAt)
		case *sipstage.MediaSpeech:
			args := []any{"after_answer", at - answeredAt, "level_dbfs", fmt.Sprintf("%.1f", ev.LevelDBFS)}
			if promptEndAt > 0 && at > promptEndAt {
				args = append(args, "after_prompt", at-promptEndAt)
			}
			if ev.Start {
				log.Info("far end started speaking", args...)
			} else {
				log.Info("far end stopped speaking", args...)
			}
		case *sipstage.MediaTimeout:
			log.Warn("no media from far end", "silence", ev.Silence)
		case *sipstage.RecordingReady:
			log.Info("recording ready", "recording_id", ev.RecordingID, "duration", ev.Duration)
		case *sipstage.CallEnded:
			log.Info("call ended", "cause", ev.Cause, "code", ev.Code, "duration", ev.Duration,
				"rx_packets", ev.Stats.RxPackets, "rx_lost", ev.Stats.RxLost, "jitter_ms", fmt.Sprintf("%.2f", ev.Stats.RxJitterMs))
			return nil
		}
	}
	return ctx.Err()
}

// talk runs after the answer: detect speech, optionally record, play the
// prompt, then hang up after o.duration.
func talk(ctx context.Context, call sipstage.Call, o options, prompt []int16, log *slog.Logger) {
	cfg := audio.DefaultSpeechConfig()
	if err := call.DetectSpeech(ctx, &cfg); err != nil {
		log.Warn("enable speech detection", "err", err)
	}
	if o.record {
		if err := call.StartRecording(ctx, sipstage.RecordRequest{}); err != nil {
			log.Warn("start recording", "err", err)
		}
	}
	answered := time.Now()
	if len(prompt) > 0 {
		select {
		case <-time.After(o.promptDelay):
		case <-call.Done():
			return
		}
		frame := sipstage.AudioFrame{Format: sipstage.AudioPCM8k, Data: audio.EncodePCM16LE(nil, prompt)}
		if err := call.SendAudio(ctx, frame); err != nil {
			log.Warn("play prompt", "err", err)
		} else {
			_ = call.Mark(ctx, "prompt_end")
		}
	}
	select {
	case <-time.After(o.duration - time.Since(answered)):
		if err := call.Hangup(ctx); err != nil && !errors.Is(err, sipstage.ErrCallEnded) {
			log.Warn("hang up", "err", err)
		}
	case <-call.Done():
	case <-ctx.Done():
	}
}
