# sipstage

sipstage is a programmable SIP endpoint written in Go. It plays one end of a
SIP call, either caller or callee. It handles signaling and RTP/SRTP media,
and exposes three things through one API: call control, an ordered event
stream, and two-way audio timestamped by the platform. You can drive it from
the Go SDK (embedded in your process or remote), over WebSocket, or over REST.

Typical uses:

- **Call testing.** Reserve a number, have the system under test call it, and
  judge the result from the events. Or dial into an SBC yourself.
- **Voice bot testing.** Stream audio both ways over WebSocket and talk to the
  system under test as a simulated user.
- **Latency measurement.** Every event and audio frame carries a timestamp from
  one monotonic platform clock. Subtracting two of them gives a latency that
  network jitter between you and the platform doesn't distort.

sipstage reports facts ("received 486", "first RTP packet 1.83 s after
answer"). It does not decide whether a call passed or failed; that is the
consumer's job.

## Features

- **Both directions**
  - *Inbound:* a session reserves a random or specific number (with a TTL and
    optional `max_calls` limit) or registers an AOR with an external SIP
    registrar (`REGISTER` with 401/407 Digest auth, 423 `Min-Expires`, and
    automatic renewal). INVITEs to that number or registered contact route to
    the session.
  - *Outbound:* dial any `sip:` or `sips:` URI, with optional outbound proxy
    loose routing (`Route: <...;lr>`), custom `From` domain, digest
    authentication (401/407), and custom headers.
- **Transports and encryption:** SIP over UDP, TCP and TLS (with certificate
  hot-reload on disk changes). SDES-SRTP is `off`, `optional` or `required`,
  set per transport and overridable per call.
- **Call control:** ring (180), early media (183 with SDP), answer, reject
  (3xx–6xx), ignore, digest challenge (401/407), hold/unhold, in-dialog
  `REFER`, arbitrary in-dialog requests/responses, hang up (BYE/CANCEL), and
  automatic rejection of unattended calls. Session refreshes by re-INVITE and
  UPDATE and RFC 4028 Session Timers are supported. A session can opt in to
  receive the raw SIP messages of its calls.
- **Codecs:** G.711 (PCMA, PCMU) and G.722, in a per-session order of
  preference. G.722 is a pure Go implementation, verified bit-exact against
  FFmpeg.
- **Media**
  - A 20 ms pacer on an absolute clock fills gaps with silence. `mark`
    reports when queued audio actually left the platform.
  - Downlink audio as PCM (8 or 16 kHz) or raw G.711.
  - Playback of uploaded WAV assets.
  - Stereo WAV recording: far end on the left, platform on the right.
  - Speech detection by energy threshold with hysteresis.
- **DTMF:** RFC 4733 telephone-events and SIP INFO, sent and received.
- **Statistics:** RFC 3550 loss, reordering and jitter for received audio.
  RTCP sender and receiver reports add loss, jitter and round-trip time for
  sent audio.
- **Ordered events and resumption:** each session keeps a sequenced event
  ring. With `detach_timeout` set, a dropped WebSocket can reconnect and resume
  from the last sequence number it saw.

### Limitations

- SRTP is SDES only (`RTP/SAVP`). DTLS-SRTP is refused.
- A mid-call re-INVITE may refresh the session or toggle hold/unhold
  (`sendonly`/`recvonly`/`inactive`/`sendrecv`). Changes of codec, address,
  profile or SRTP key get 488.
- Reliable provisional responses (PRACK, `100rel`) are not supported. An INVITE
  that requires them gets 420.
- No Opus or G.729: both would need cgo, and the binary is static.
- A session carries media for at most one call at a time (`media_busy`
  otherwise), so its single audio channel is never ambiguous. Open more
  sessions for parallel calls.
- One process, no shared state. Number routing and call history are in
  memory. Recordings and assets are files with JSON sidecars. Each process uses
  one RTP port range.

## Quick start

Requires Go 1.27. `make check` also needs
[golangci-lint](https://golangci-lint.run/).

```bash
make build     # bin/sipd, bin/callee, bin/caller
make run       # start sipd with configs/sipd.example.yaml
curl -s http://127.0.0.1:9090/readyz
```

In a second terminal, reserve a number and wait for a call:

```bash
SIPSTAGE_TOKEN=local-sipstage-token-0123456789 \
  bin/callee -remote ws://127.0.0.1:8080/v1/ws
# dial 9482716305 (reserved until 15:10:00)
```

In a third terminal, call that number:

```bash
SIPSTAGE_TOKEN=local-sipstage-token-0123456789 \
  bin/caller -remote ws://127.0.0.1:8080/v1/ws \
  -target sip:9482716305@127.0.0.1:5060
```

Both sides print the setup time, the arrival of the first packet and the first
speech, and RTP loss and jitter at hang-up.

## Programs

| Program | Purpose |
|---|---|
| `sipd` | The platform server: SIP, RTP, REST and WebSocket API, admin endpoints. |
| `callee` | Example consumer that reserves a number and answers calls to it. It can ring, play a prompt and record. |
| `caller` | Example consumer that dials a URI. Supports `;transport=tcp\|tls`, `-srtp`, `-prompt` and `-record`. |

`callee` and `caller` connect to a running `sipd` with `-remote` (token from
`SIPSTAGE_TOKEN`), or start a platform in-process from a config file with
`-config`. Run either with `-h` for all flags.

## Configuration

`sipd` reads YAML. `${NAME}` references are expanded from the environment;
an unset variable is a startup error, and full-line comments are skipped. Copy
[configs/sipd.example.yaml](configs/sipd.example.yaml) to `configs/sipd.yaml`.
That path is git-ignored. Keep secrets in the environment, not in the file.

| Section | Meaning |
|---|---|
| `region` | Deployment name, added to logs and to every metric as a label. |
| `api.tokens` | One entry per consumer. Each token has an `owner`, the `numbers` it may reserve (such as `"9*"`), and the `dial_targets` it may call (an exact host, `"10.*"` or `"*"`). |
| `sip.transports` | At most one listener each for `udp`, `tcp` and `tls`, with TLS files and the default `srtp` mode. |
| `sip.public_ip`, `media.public_ip` | Addresses advertised in `Via`, `Contact`, `From` and SDP. |
| `sip.allowed_sources` | CIDRs allowed to send INVITEs. On a public address, set it to your SBC's egress range; scanners probe SIP ports constantly. |
| `sip.session_expires`, `sip.min_se` | Optional RFC 4028 SIP Session Timers interval and minimum (`0` disables active proposals). |
| `media.port_min`, `media.port_max` | RTP/RTCP port range (default 20000–29999). |
| `numbers`, `calls`, `storage` | Number prefix and TTL limits, call limits and timers, retention of recordings and history. |

### Ports

| Port | Protocol | Use |
|---|---|---|
| 8080 | HTTP, WebSocket | API under `/v1`, requires `Authorization: Bearer <token>` |
| 9090 | HTTP | Admin endpoints `/healthz`, `/readyz`, `/version`, `/metrics`. Bind to a private address. |
| 5060, 5061 | UDP, TCP, TLS | SIP, as listed in `sip.transports` |
| 20000–29999 | UDP | RTP and RTCP |

`/metrics` serves Prometheus text. It includes:
- `sipstage_sessions_active`, `sipstage_numbers_active`, `sipstage_calls_active`
- `sipstage_calls_total`, `sipstage_calls_ended_total{cause}`
- `sipstage_unexpected_calls_total`, `sipstage_sip_dropped_total`

### Container

```bash
make image     # builds sipstage/sipd:<version> from deploy/Dockerfile
```

The image holds only `sipd` and loads `/app/configs/sipd.yaml`. SIP and RTP
need the real address and a wide UDP range, so `--network host` is the simplest
way to run it.

## Using the platform

### Go

Consumers depend only on `pkg/sipstage`. The same code runs against a remote
`sipd` or an embedded platform:

```go
// Remote:
var p sipstage.Platform = client.New("ws://127.0.0.1:8080/v1/ws", token)
// Embedded:
// cfg, err := local.LoadConfig("configs/sipd.yaml")
// p, err := local.Start(ctx, cfg, logger, local.Options{Owner: "my-app"})

s, err := p.Open(ctx, sipstage.SessionOptions{
	Audio:         sipstage.AudioPCM8k,
	DetachTimeout: 30 * time.Second, // keep the session through short disconnects
})
if err != nil {
	return err
}
defer s.Close()

r, err := s.Reserve(ctx, sipstage.ReserveRequest{TTL: 5 * time.Minute, MaxCalls: 1})
if err != nil {
	return err
}
// Have the system under test call r.Number.

for e := range s.Events(ctx, 0) {
	switch ev := e.(type) {
	case *sipstage.CallIncoming:
		call, _ := s.Call(ev.CallID)
		_ = call.Answer(ctx)
	case *sipstage.CallEnded:
		return nil
	}
}
```

- **Pooled frames.** Frames from `call.Audio()` come from a reference-counted
  pool. Call `f.Release()` when done to recycle them; forgetting only leaves
  them to the GC. Call `f.Mutable()` before changing `f.Data` in place.
- **Reconnects.** `client.New` reconnects by default (turn it off with
  `client.WithReconnect(false)`). With `DetachTimeout` set, it resumes the
  session and replays the events it missed. Commands sent while the
  connection is down return `client.ErrDisconnected`.

### WebSocket and REST

Clients in other languages speak the WebSocket protocol on `/v1/ws` using
either `sipstage.v1` (binary frames with raw audio) or `sipstage.v1.json`
(UTF-8 JSON text frames with base64 audio). REST covers call history, event
logs, recordings and assets. Both are specified in
[docs/protocol.md](docs/protocol.md). `pkg/protocol` is the reference codec.

## Development

```bash
make check     # go vet, golangci-lint (with depguard) and go test -race
make test      # tests only
make cover     # coverage summary
make fuzz      # fuzz the protocol decoder for 30 s
make fmt       # gofmt
```

All tests run on loopback and need no external services. See
[CONTRIBUTING.md](CONTRIBUTING.md) for the design rules and code conventions.

### Layout

```text
cmd/
  sipd/                 platform server
  callee/ caller/       example consumers
pkg/                    public API; consumers import only this
  sipstage/             Platform, Session, Call, events, AudioFrame
  sipstage/local/       embedded implementation
  client/               remote implementation over WebSocket
  protocol/             WebSocket frames and messages
  api/                  REST response types
  audio/                PCM, levels, speech detection, resampling, WAV
  buf/                  pooled reference-counted buffers
  envsubst/ logging/    config expansion, structured logging
internal/
  engine/               sessions, numbers, call state, event fan-out
  engine/port/          interfaces the engine needs from its adapters
  sip/                  SIP transports and dialogs (sipgo)
  media/                RTP/SRTP, pacer, codecs, RTCP, DTMF, recording (diago)
  transport/httpapi/    REST and admin HTTP (chi)
  transport/ws/         WebSocket sessions (gws)
  store/                call history, recordings, assets
  eventlog/             sequenced per-session event ring
  config/ app/          config loading and wiring
configs/                example configuration
deploy/                 container build
```

## License

Apache License 2.0. See [LICENSE](LICENSE).
