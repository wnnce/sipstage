# sipstage

## Overview

sipstage is a programmable SIP endpoint written in Go. It plays one end of a
call: number reservation, call control, two-way audio timestamped by the
platform, and an ordered stream of events. The public API is the Go package
`pkg/sipstage`; WebSocket and REST are serializations of it.

- `cmd/sipd`: the server.
- `cmd/callee`, `cmd/caller`: example programs built on `pkg/`.

Read [README.md](README.md) and [docs/protocol.md](docs/protocol.md) first.

## Commands

```bash
make check     # vet + golangci-lint + go test -race; must pass before every commit
make build     # bin/sipd, bin/callee, bin/caller
make run       # start sipd with configs/sipd.example.yaml
make test      # tests only
make cover     # coverage summary
make fuzz      # fuzz the protocol decoder for 30 s
make fmt       # gofmt
make tidy      # go mod tidy
```

## Rules

1. **Report facts, not verdicts.** Code in `internal/` and `pkg/` states what
   happened ("received 486", "first RTP 1.83 s after answer") and never
   decides whether a call succeeded. Media features (speech detection,
   recording, playback, resampling) are off by default; the caller of the API
   turns them on and supplies the parameters.
2. **Dependencies point one way.** `internal/` and `pkg/` never import
   `cmd/`. Every `cmd/` except `cmd/sipd` imports only `pkg/`. depguard
   enforces this.
3. **Timestamps come from the platform.** Every event is stamped with one
   monotonic platform clock. Audio frames carry the RTP arrival time; `mark`
   reports when queued audio actually left. Latency is the difference of two
   platform timestamps, never WebSocket send/receive times.
4. **Refuse what isn't supported.** Forking, multiple early dialogs,
   PRACK/`100rel`, DTLS-SRTP and media changes in a re-INVITE are rejected
   clearly and reported. Leave RFC details to sipgo.
5. **The wire protocol is a contract.** A change to commands, events, error
   codes, frame layout or REST shapes updates `docs/protocol.md` and
   `pkg/protocol` (with its fuzz tests) in the same commit. Unimplemented
   items are marked *planned*.
6. **No credentials in the repository.** Configs reference secrets as
   `${ENV}`; only `configs/*.example.yaml` is tracked. Docs name environment
   variables, never values. Examples and tests use RFC 5737 addresses
   (`192.0.2.0/24`, `198.51.100.0/24`, `203.0.113.0/24`) and RFC 2606 domains
   (`example.com`).
7. **No cgo.** The binaries are static.

## Code conventions

[CONTRIBUTING.md](CONTRIBUTING.md) has the long form.

- **Go 1.27.** Use stable newer features: `iter.Seq`, generics, `netip`,
  `sync.WaitGroup.Go`, `context.AfterFunc`, `slices`, `maps`. Avoid
  experiments such as `encoding/json/v2`.
- **Layout.** `internal/` is the default home. `pkg/` holds only the public
  API and general-purpose utilities. Don't create a package until it has code.
  sipgo and diago types stay inside `internal/sip` and `internal/media`.
- **Dependencies.** `sipgo`, `diago` (its `media` package, with `pion/rtp` and
  `pion/rtcp`), `chi`, `gws`, `yaml.v3`, `lumberjack`, and `testify` for
  tests. A new dependency needs a reason the standard library and this set
  can't cover, and a compatible license.
- **Dependency injection.** Constructors take dependencies explicitly; wiring
  lives in `cmd/*/main.go` and `internal/app`. Interfaces are defined where
  they are used and kept small. The engine's SIP, media and storage interfaces
  live in `internal/engine/port`; adapters depend on `port`, never on the
  engine. Compile-time implementation assertions go in `internal/app/ports.go`.
- **HTTP.** `internal/transport/httpapi` is split by domain:
  `biz/<domain>/` has `handler.go` and `route.go`, and the handler embeds
  `base.Handler`. Middleware lives in `middleware/`. Responses are `pkg/api`
  structs, never maps or internal types. Errors map to status codes in one
  place, `base`.
- **Lifetimes are contexts.**
  - An object whose lifetime is a context stores it as a field, derived with
    `context.WithCancelCause`. Closing is `cancel(cause)`; no separate
    `closed` flag.
  - The cause says why it ended and becomes the end reason in events.
  - Cleanup after cancellation uses `context.WithoutCancel` plus a timeout.
  - Long-lived objects never derive from an HTTP request context.
  - Start goroutines with `sync.WaitGroup.Go`; to close, cancel first, then
    wait.
- **Concurrency.**
  - Each call has one main loop that owns its state; public methods post
    closures to it.
  - The main loop never blocks on the network (waiting for an ACK, say). Do
    that in a goroutine and post the result back.
  - A single independent field uses a typed `sync/atomic` value. Use a mutex
    only when several fields change together.
  - Real-time audio drops rather than queues: bounded channels drop the
    oldest frame and count it.
- **Memory on the media path.** 20 ms frame buffers come from `pkg/buf` pools
  and are reference-counted. Shared buffers are read-only; call `Mutable`
  before writing. Hand ownership over with the reference; `Retain` if you
  still need it, `Release` when done. New hot-path code comes with a benchmark
  showing it doesn't allocate.
- **Errors.** Wrap with `%w` and a package prefix (`sip: ...`). Export
  sentinel errors and match them with `errors.Is`.
- **Logs.** Use `pkg/logging`. Attach `number`, `call_id`, `session_id` and
  `owner` to the object's context, then log with `logger.InfoContext(ctx, ...)`.
- **Readability first.** State machines are transition tables. Prefer a clear
  refusal over a clever branch.
- **Language.** Code, comments, docs and commit messages are in English.

## Testing

- Every package has unit tests, and all tests run with `-race`.
- Use testify: `require` for preconditions, `assert` for results.
- Timing-dependent tests (TTLs, pacing, timeouts, scheduled commands) run
  under `testing/synctest` in virtual time instead of injecting a clock.
- Protocol decoders in `pkg/protocol` have fuzz tests; run `make fuzz` after
  touching them.
- SIP and media integration tests run over loopback: the test UAC in
  `internal/siptest` calls the platform in the same process with real RTP.
  Real UDP I/O isn't controlled by virtual time, so those tests use real time
  and short timeouts.
- Tests never depend on external services or networks.
- A bug fix comes with a test that fails without the fix.

## Commits

- **Format:** one line, `<type>: <description>` or
  `<type>(<scope>): <description>`. No body, no trailers.
- **Description:** lowercase imperative, no trailing period, 72 characters at
  most for the whole line.
- **type:**
  - `feat`: new functionality
  - `fix`: bug fix
  - `refactor`: no behavior change
  - `perf`: performance
  - `test`: tests only
  - `docs`: documentation
  - `ci`: CI configuration
  - `build`: build, dependencies, Dockerfile
  - `chore`: anything else
- **scope (optional):** the package, e.g. `sip`, `media`, `engine`,
  `protocol`, `client`, `httpapi`, `ws`, `config`, `callee`, `caller`.
- **Granularity:** one change per commit, and every commit passes
  `make check` on its own.
- **Examples:**
  - `feat(sip): add tcp and tls transports`
  - `fix(media): keep rtp timestamps monotonic after clear`
  - `test(sip): cover tls loopback calls`
