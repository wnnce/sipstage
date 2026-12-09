# Contributing

Thanks for your interest in sipstage. This document covers the design rules
and code conventions that keep the code base small and readable. Read
[docs/protocol.md](docs/protocol.md) first.

## Before you send a change

```bash
make check     # go vet + golangci-lint + go test -race; must pass
make fuzz      # when you touch pkg/protocol
```

- Keep one change per commit, and make every commit pass `make check` on its
  own.
- Commit messages are one line: `<type>(<scope>): <description>`.
  - `type` is one of `feat`, `fix`, `refactor`, `perf`, `test`, `docs`, `ci`,
    `build` or `chore`.
  - `scope` is optional and names the package, for example `sip`, `media`,
    `engine` or `protocol`.
  - Write the description as a lowercase imperative, with no trailing period,
    72 characters at most. Example: `fix(media): keep rtp timestamps monotonic
    after clear`.
- Never commit credentials. Configs reference secrets as `${ENV}`; only
  `configs/*.example.yaml` is tracked.

## Design rules

1. **Report facts, not verdicts.** Code in `internal/` and `pkg/` states what
   happened and never decides whether a call succeeded. Media features
   (speech detection, recording, playback) are off by default; the caller of
   the API turns them on and supplies the parameters.
2. **Dependencies point one way.** `internal/` and `pkg/` never import
   `cmd/`. Every `cmd/` except `cmd/sipd` imports only `pkg/`. depguard
   enforces this.
3. **Timestamps come from the platform.** Every fact is stamped with the
   platform's monotonic clock. Audio frames carry the RTP arrival time, and
   `mark` reports when audio was actually sent.
4. **Refuse what you don't support.** Reject an unsupported SIP case (forking,
   multiple early dialogs, PRACK, media changes in a re-INVITE) clearly and
   report it, rather than adding hard-to-follow branches to cover it.

## Code conventions

### Layout

- `internal/` is the default home for code. `pkg/` holds only the public API
  and general-purpose utilities.
- Don't create a package until it has code.
- sipgo and diago types stay inside `internal/sip` and `internal/media`.

### Dependency injection

- Pass dependencies explicitly through constructors. Wiring lives in
  `cmd/*/main.go` and `internal/app`.
- Define interfaces where they are used, and keep them small.
- The engine's SIP, media and storage interfaces live in
  `internal/engine/port`. Adapters depend on `port`, never on the engine.
  Compile-time assertions of who implements what are in
  `internal/app/ports.go`.

### HTTP

- `internal/transport/httpapi` is split by domain. Each `biz/<domain>/` has a
  `handler.go` and a `route.go`, and its handler embeds `base.Handler`.
  Middleware lives in `middleware/`.
- Responses are the structs in `pkg/api`, never maps or internal types.
- Errors become status codes in one place, `base`.

### Lifetimes are contexts

- An object whose lifetime is a context stores that context as a field,
  derived with `context.WithCancelCause`. Closing it is `cancel(cause)`; don't
  add a separate `closed` flag.
- The cause says why it ended and becomes the end reason in events.
- Cleanup after cancellation uses `context.WithoutCancel` plus a timeout.
- Long-lived objects never derive from an HTTP request context.
- Start goroutines with `sync.WaitGroup.Go`. To close, cancel first, then
  wait.

### Concurrency

- Each call has one main loop that owns its state. Public methods post
  closures to it.
- The main loop never blocks on the network (waiting for an ACK, say). Do that
  in a goroutine and post the result back.
- For a single independent field, use a typed `sync/atomic` value. Use a mutex
  only when several fields must change together.
- Real-time audio drops rather than queues: bounded channels drop the oldest
  frame and count it.

### Memory on the media path

- Each 20 ms frame buffer comes from a `pkg/buf` pool and is reference-counted.
  Shared buffers are read-only; call `Mutable` before writing.
- Hand ownership over with the reference. If you still need the buffer,
  `Retain` it first. `Release` it when done.
- New hot-path code comes with a benchmark showing it doesn't allocate.

### Errors and logs

- Wrap errors with `%w` and a package prefix (`sip: ...`). Export sentinel
  errors and match them with `errors.Is`.
- Log with `pkg/logging`. Attach fields such as `number`, `call_id`,
  `session_id` and `owner` to the object's context, then log with
  `logger.InfoContext(ctx, ...)`.

### Go version

Go 1.27. Use stable newer features freely: `iter.Seq`, generics, `netip`,
`sync.WaitGroup.Go`, `context.AfterFunc`, `slices`, `maps`. Avoid experiments
such as `encoding/json/v2`.

## Tests

- Every package has unit tests, run with `-race`.
- Use testify: `require` for preconditions, `assert` for results.
- Timing-dependent tests (TTLs, pacing, timeouts) run under `testing/synctest`.
- Protocol decoders have fuzz tests.
- SIP and media integration tests run over loopback: a test UAC in
  `internal/siptest` calls the platform in the same process, with real RTP. No
  external services.

## Dependencies

The current set:
- `sipgo`: SIP
- `diago` (its `media` package, which brings `pion/rtp` and `pion/rtcp`): media
- `chi`: HTTP routing
- `gws`: WebSocket
- `yaml.v3`: configuration
- `lumberjack`: log rotation
- `testify`: tests only

A new dependency needs a reason in the pull request: what it does that the
standard library or the existing set can't, and its license. The binary must
stay static, so no cgo.
