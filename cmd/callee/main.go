// Command callee is a minimal sipstage consumer: it reserves a number,
// answers calls to it, plays a prompt and reports when the caller's first
// packet and first speech arrived. It is a smoke test and an example
// of a business program: it depends only on pkg/.
//
// Embedded platform:  callee -config configs/sipd.yaml
// Remote platform:    SIPSTAGE_TOKEN=... callee -remote ws://host:8080/v1/ws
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
	"github.com/wnnce/sipstage/pkg/logging"
	"github.com/wnnce/sipstage/pkg/sipstage"
	"github.com/wnnce/sipstage/pkg/sipstage/local"
)

type options struct {
	config   string
	remote   string
	number   string
	ttl      time.Duration
	ring     time.Duration
	duration time.Duration
	prompt   string
	record   bool
	calls    int
}

func main() {
	var o options
	flag.StringVar(&o.config, "config", "configs/sipd.yaml", "platform config for embedded mode")
	flag.StringVar(&o.remote, "remote", "", "remote platform WebSocket URL; token from SIPSTAGE_TOKEN")
	flag.StringVar(&o.number, "number", "", "specific number to reserve (default: random)")
	flag.DurationVar(&o.ttl, "ttl", 10*time.Minute, "reservation lifetime")
	flag.DurationVar(&o.ring, "ring", time.Second, "ringing time before answering")
	flag.DurationVar(&o.duration, "duration", 20*time.Second, "hang up this long after answering")
	flag.StringVar(&o.prompt, "prompt", "", "mono 8 kHz WAV to play after answering (default: a 1 s tone)")
	flag.BoolVar(&o.record, "record", false, "record each call")
	flag.IntVar(&o.calls, "calls", 1, "exit after this many calls")
	flag.Parse()

	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	if err := run(o, log); err != nil && !errors.Is(err, context.Canceled) {
		log.Error("callee failed", "err", err)
		os.Exit(1)
	}
}

func run(o options, log *slog.Logger) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	platform, closePlatform, err := connect(ctx, o, log)
	if err != nil {
		return err
	}
	defer closePlatform()

	prompt, err := loadPrompt(o.prompt)
	if err != nil {
		return err
	}
	s, err := platform.Open(ctx, sipstage.SessionOptions{Audio: sipstage.AudioNone, Labels: map[string]string{"app": "callee"}})
	if err != nil {
		return err
	}
	defer func() { _ = s.Close() }()
	r, err := s.Reserve(ctx, sipstage.ReserveRequest{Number: o.number, TTL: o.ttl})
	if err != nil {
		return err
	}
	fmt.Printf("dial %s (reserved until %s)\n", r.Number, r.ExpiresAt.Format(time.TimeOnly))

	return handleCalls(ctx, s, o, prompt, logging.With(ctx, "number", r.Number), log)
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
	p, err := local.Start(ctx, cfg, log, local.Options{Owner: "callee"})
	if err != nil {
		return nil, nil, err
	}
	return p, p.Close, nil
}

// handleCalls answers calls one at a time until o.calls have ended.
func handleCalls(ctx context.Context, s sipstage.Session, o options, prompt []int16, logCtx context.Context, log *slog.Logger) error {
	var (
		handled  int
		answered = map[string]time.Duration{}
	)
	for e := range s.Events(ctx, 0) {
		id := e.Header().CallID
		switch ev := e.(type) {
		case *sipstage.CallIncoming:
			log.InfoContext(logCtx, "incoming call", "call_id", id, "from", ev.From,
				"source", ev.Source.String(), "transport", ev.Transport, "codecs", ev.Codecs)
			call, _ := s.Call(id)
			go answer(ctx, call, o, prompt, log)
		case *sipstage.CallAnswered:
			answered[id] = ev.At
			log.InfoContext(logCtx, "answered", "call_id", id, "codec", ev.Codec, "srtp", ev.SRTP, "remote_media", ev.RemoteMedia)
		case *sipstage.MediaFirstPacket:
			if ev.Direction == "rx" {
				log.InfoContext(logCtx, "first packet from caller", "call_id", id, "after_answer", ev.At-answered[id], "from", ev.Remote)
			}
		case *sipstage.MediaSpeech:
			if ev.Start {
				log.InfoContext(logCtx, "caller speech started", "call_id", id, "after_answer", ev.At-answered[id], "level_dbfs", ev.LevelDBFS)
			}
		case *sipstage.MediaMark:
			log.InfoContext(logCtx, "prompt finished", "call_id", id, "after_answer", ev.At-answered[id])
		case *sipstage.MediaTimeout:
			log.WarnContext(logCtx, "no media from caller", "call_id", id, "silence", ev.Silence)
		case *sipstage.RecordingReady:
			log.InfoContext(logCtx, "recording ready", "call_id", id, "recording_id", ev.RecordingID, "duration", ev.Duration)
		case *sipstage.CallEnded:
			log.InfoContext(logCtx, "call ended", "call_id", id, "cause", ev.Cause, "code", ev.Code,
				"duration", ev.Duration, "rx_packets", ev.Stats.RxPackets, "rx_lost", ev.Stats.RxLost,
				"jitter_ms", ev.Stats.RxJitterMs)
			if handled++; handled >= o.calls {
				return nil
			}
		case *sipstage.NumberReleased:
			return fmt.Errorf("number %s released: %s", ev.Number, ev.Reason)
		}
	}
	return ctx.Err()
}

// answer rings, answers, plays the prompt and hangs up after o.duration.
func answer(ctx context.Context, call sipstage.Call, o options, prompt []int16, log *slog.Logger) {
	steps := []struct {
		name string
		fn   func() error
	}{
		{"ring", func() error { return call.Ring(ctx) }},
		{"wait", func() error { return sleep(ctx, o.ring) }},
		{"answer", func() error { return call.Answer(ctx) }},
		{"detect speech", func() error {
			cfg := audio.DefaultSpeechConfig()
			return call.DetectSpeech(ctx, &cfg)
		}},
		{"record", func() error {
			if !o.record {
				return nil
			}
			return call.StartRecording(ctx, sipstage.RecordRequest{})
		}},
		{"play", func() error {
			return call.SendAudio(ctx, sipstage.AudioFrame{Format: sipstage.AudioPCM8k, Data: audio.EncodePCM16LE(nil, prompt)})
		}},
		{"mark", func() error { return call.Mark(ctx, "prompt_end") }},
		{"talk", func() error {
			select {
			case <-call.Done():
				return sipstage.ErrCallEnded
			case <-time.After(o.duration):
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}},
		{"hangup", func() error { return call.Hangup(ctx) }},
	}
	for _, step := range steps {
		if err := step.fn(); err != nil {
			if !errors.Is(err, sipstage.ErrCallEnded) {
				log.WarnContext(ctx, "call step failed", "call_id", call.ID(), "step", step.name, "err", err)
			}
			return
		}
	}
}

func loadPrompt(path string) ([]int16, error) {
	if path == "" {
		return audio.Tone(440, time.Second, audio.Rate8k, 8000), nil
	}
	return audio.ReadMonoWAV8k(path)
}

func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-time.After(d):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
