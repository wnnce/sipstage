# Protocol

sipstage's API is the Go package `pkg/sipstage`. This document specifies its
serialization over WebSocket and REST, and every operation the platform
offers.

- Go consumers use `pkg/sipstage/local` (embedded) or `pkg/client` (remote).
  Both implement the same interfaces.
- Other languages implement the WebSocket protocol below. `pkg/protocol` is the
  reference frame codec.

Items marked *planned* are not implemented yet.

## 1. Connections and sessions

- Endpoint: `GET /v1/ws` with `Authorization: Bearer <token>` and
  `Sec-WebSocket-Protocol` selecting a supported codec:
  - `sipstage.v1`: binary framing with raw audio payloads (section 2).
  - `sipstage.v1.json`: UTF-8 JSON text frames with base64 audio payloads (section 8).
  Different clients may connect concurrently with different codecs, and a
  detached session may be resumed using a different codec.
- One WebSocket carries one session. The first command must be one of:
  - `session.open`: create a session with the options in section 4.
  - `session.resume`: reattach to a detached session with
    `{"session_id": "...", "after_seq": n}`. The platform replays events with
    a sequence number greater than `n`.
- The `detach_timeout` session option decides what a disconnect does:
  - `0`: the session ends with the connection.
  - Greater than `0`: the session is kept that long. Its numbers keep routing
    and its calls keep producing events.
- When a session ends, the platform flushes its remaining events, then closes
  the connection with code 1000.
- Only one call per session has media at a time. Audio frames in both
  directions belong to that call, so they carry no call ID. Answering a second
  call returns `media_busy`.

## 2. Frames

Every WebSocket binary message is one frame. Integers are big-endian.

```text
0      1      2      3      4                8
| 'S'  | 'P'  | type | enc  | size (u32)     | payload...
```

| type | Name | Direction | enc | Payload |
|---|---|---|---|---|
| 0x01 | Audio | both | 0x00 raw | audio header + samples |
| 0x02 | Command | consumer → platform | 0x01 json | a command |
| 0x03 | Event | platform → consumer | 0x01 json | an event, or a command's `ack` |
| 0x04 | Error | platform → consumer | 0x01 json | a failed command or a protocol error |

`size` is the payload length. WebSocket messages are already delimited; the
field is there for validation and for stream transports. Text frames are
rejected.

### Audio header

An Audio payload starts with 16 bytes:

```text
0                8          12        14     15     16
| ts_ns (u64)    | rtp_ts   | rtp_seq | flags| fmt  | samples...
```

| Field | Downlink (platform → consumer) | Uplink (consumer → platform) |
|---|---|---|
| `ts_ns` | When the RTP packet reached the platform, in ns since session start | 0 |
| `rtp_ts`, `rtp_seq` | RTP timestamp and sequence number | 0 |
| `flags` | bit 0: loss before this frame; bit 1: RTP marker; bit 2: silence filled by the platform | 0 |
| `fmt` | downlink format | format of this frame |

`fmt` values:
- `0x01`: PCM16LE, 8 kHz
- `0x02`: PCM16LE, 16 kHz
- `0x03`: PCMU
- `0x04`: PCMA

- Downlink frames are 20 ms each.
  - Out-of-order and duplicate packets are counted but not delivered.
  - If the consumer falls behind, the oldest frames are dropped and counted
    in `media.stats.dropped`.
- Uplink frames can be any length. The platform queues and resamples them to
  the call's rate, then sends on an absolute 20 ms schedule. When the queue is
  empty it sends silence.

## 3. Commands, acks and errors

A command:

```json
{"id": "7", "type": "call.answer", "call_id": "c_…", "params": {...}}
```

- The consumer chooses `id`; the reply echoes it. Commands run one at a time,
  in the order they arrive.
- Without `call_id`, a command applies to the session's current media call.

Success is an Event frame:

```json
{"type": "ack", "id": "7", "result": {...}}
```

Failure is an Error frame:

```json
{"id": "7", "code": "number_in_use", "message": "..."}
```

Protocol errors that belong to no command have an empty `id`.

### Error codes

| code | Meaning | REST status |
|---|---|---|
| `invalid_argument` | bad parameters | 400 |
| `unauthorized` | invalid token | 401 |
| `number_forbidden` | number outside the token's `numbers` | 403 |
| `dial_forbidden` | target outside the token's `dial_targets` | 403 |
| `not_found` | no such number, call, recording or asset for this owner | 404 |
| `number_in_use` | number already reserved | 409 |
| `invalid_state` | not allowed in the current state | 409 |
| `media_busy` | another call in this session has media | 409 |
| `call_ended` | the call has ended | 410 |
| `session_closed` | the session is closed | 410 |
| `pool_full` | reservation limit reached | 503 |
| `internal` | platform error | 500 |

## 4. Commands

All durations in JSON are integer nanoseconds.

### Sessions, numbers and dialing

| Command | Params | Ack result |
|---|---|---|
| `session.open` | session options | `{"session_id", "options"}` |
| `session.resume` | `{"session_id", "after_seq"}` | `{"session_id", "options", "media_call_id"}` |
| `session.close` | none | none; the session ends and the connection closes |
| `number.reserve` | `{"number"?, "ttl"?, "max_calls"?, "labels"?}` | the reservation |
| `number.release` | `{"number"}` | none |
| `registration.register` | `{"aor", "registrar"?, "proxy"?, "username"?, "password"?, "expires"?, "headers"?}` | the registration (`id`, `aor`, `registrar`, `contact_user`, `transport`, `expires`, `expires_at`) |
| `registration.unregister` | `{"id"}` | none |
| `call.dial` | `{"target", "proxy"?, "from"?, "display_name"?, "headers"?, "timeout"?, "username"?, "password"?, "srtp"?}` | the call (`direction: outbound`) |

Session options:

| Field | Meaning |
|---|---|
| `audio` | Downlink format: `pcm8k` (default), `pcm16k`, `g711` (the negotiated G.711, passed through) or `none`. |
| `codecs` | Codec preference, most preferred first: `PCMA`, `PCMU`, `G722` (case-insensitive). Default `["PCMA", "PCMU"]`. See the rules below. |
| `sip_trace` | Push raw SIP messages as `sip.rx` and `sip.tx`. |
| `unattended` | `{"after": ns, "code": 480}`: reject an incoming call with this code if it gets no ring, answer or reject in time. |
| `media_timeout` | How long without RTP before `media.timeout`. Defaults to the platform setting. |
| `detach_timeout` | How long to keep the session after a disconnect. `0` means don't keep it. |
| `labels` | Consumer-defined labels, included in logs and history. |

Codec rules:
- Outbound calls offer the codecs in the preference order.
- Inbound calls answer with the first preferred codec the offer contains,
  plus telephone-event.
- `audio: g711` cannot be combined with `G722`.

Dialing:
- `target` looks like `sip:1000@198.51.100.10:5060`.
- `proxy` is an optional outbound proxy SIP URI (e.g. `sip:198.51.100.10:5060;transport=tcp`).
  When set, the INVITE carries a loose-routing `Route` header to the proxy
  while `Request-URI` stays `target`; the proxy selects the transport and is
  checked against `dial_targets`.
- `from` accepts a user part (`"alice"`), `"user@domain"`, or a full `sip:` /
  `sips:` URI.
- UDP is the default. `;transport=tcp`, `;transport=tls` or a `sips:` URI
  selects TCP or TLS. The platform must be listening on that transport,
  otherwise the result is `invalid_argument`.
- `srtp` is `off`, `optional` or `required` and overrides the transport's
  setting. If the answer doesn't match, the call is hung up and the end cause
  explains why.
- The next-hop host (`proxy` when set, otherwise `target`) must be within the
  token's `dial_targets`, otherwise `dial_forbidden`.
- `timeout` is how long to wait for an answer (default 60 s). After that the
  platform sends CANCEL and the call ends with `no_answer`.
- On 401 or 407 the platform answers the digest challenge with `username` and
  `password`.
- An outbound call takes the session's media slot like an inbound one.

Reservations:
- Without `number`, a random number with the platform prefix is generated.
- A given `number` must be within the token's `numbers`.
- `ttl` defaults to the platform default and is capped by the platform
  maximum.
- After `max_calls` calls the number is released.

Registrations:
- `aor` is the SIP Address-of-Record (`sip:user@domain`). `registrar` defaults
  to the host of `aor`; `proxy` optionally loose-routes through an outbound
  proxy. The next-hop host must be within `dial_targets`.
- The platform answers 401/407 Digest challenges (using `username`/`password`;
  `username` defaults to the `aor` user), honors `423 Interval Too Brief` via
  `Min-Expires`, and renews automatically before expiry until
  `registration.unregister` or session close (which sends `Expires: 0`).
- Inbound INVITEs addressed to the registration's `contact_user` (or
  unambiguously to the `aor` user) route directly to the session.

### Call control

| Command | Params | SIP behavior |
|---|---|---|
| `call.ring` | `{"headers"?}` | 180 |
| `call.early_media` | `{"headers"?}` | 183 with SDP. Starts early media and emits `call.early_media`; answer or reject as usual afterwards. |
| `call.answer` | `{"headers"?}` | 200 with SDP (the same SDP as early media, if any). Acked once the ACK arrives. |
| `call.reject` | `{"code", "reason"?, "headers"?}` | 3xx–6xx final response |
| `call.hangup` | `{"headers"?}` | BYE once answered; before that, 480 for inbound and CANCEL for outbound |
| `call.challenge` | `{"code"?, "realm"?, "nonce"?, "algorithm"?, "headers"?}` | 401 (default) or 407 Digest challenge (`WWW-Authenticate` / `Proxy-Authenticate`) |
| `call.ignore` | none | Keep an inbound call open after 100 Trying with no final response (cancels unattended timeout and suppresses auto-480) |
| `call.hold`, `call.unhold` | none | In-dialog re-INVITE switching media direction (`a=sendonly` / `a=sendrecv`) |
| `call.refer` | `{"refer_to", "headers"?}` | In-dialog RFC 3515 `REFER` with `Refer-To` |
| `call.request` | `{"method", "headers"?, "content_type"?, "body"?}` | Send an arbitrary in-dialog SIP request; ack result is `{"code", "reason", "headers"?, "body"?}` |
| `call.respond` | `{"request_id", "code", "reason"?, "headers"?, "content_type"?, "body"?}` | Answer an inbound in-dialog request reported by `call.request` |

`headers` is a list: `[{"name": "X-Test", "value": "1"}]`.

Early media and 100rel:
- On an outbound call, a 1xx with SDP (usually 183) starts early media and
  emits `call.early_media`. The 200 must then carry the same SDP or none,
  otherwise the call is hung up.
- During early media the call state is `early`. Audio, playback, recording and
  RFC 4733 DTMF all work. `call.ended.duration_ns` still counts from the
  answer.
- Reliable provisional responses (PRACK) are not supported. An INVITE with
  `Require: 100rel` gets 420 with `Unsupported: 100rel`.

### Media

These work only on a call that is answered or has early media.

| Command | Params | Behavior |
|---|---|---|
| uplink Audio frame | | Queued and sent at a 20 ms pace. |
| `media.mark` | `{"name"}` | Puts a marker in the send queue. `media.mark` is emitted when playback reaches it. |
| `media.clear` | none | Drops queued audio that hasn't been sent, for barge-in. |
| `media.play` | `{"asset_id", "loop"?}` | Plays an uploaded asset, then emits `media.play_done`. |
| `media.speech_detect` | `{"config": {"threshold_dbfs", "min_speech", "min_silence"}}`, or `null` to turn it off | Speech detection on the received audio. |
| `media.record_start` | `{"retention"?}` | Starts a stereo WAV recording: far end on the left, platform on the right. |
| `media.record_stop` | none | Stops recording and emits `recording.ready`. |
| `media.dtmf` | `{"digits", "method"?, "duration"?, "gap"?}` | Sends DTMF. Acked at once; `media.dtmf_tx` follows each digit as it is sent. |

DTMF:
- `digits` may contain `0-9`, `*`, `#` and `A-D`.
- `duration` is the length of each digit: 40 ms to 2 s, default 100 ms.
- `gap` is the pause after each digit: up to 2 s, default 100 ms.
- `method: rfc4733` (the default) puts the digits in the uplink queue, in order
  with the surrounding audio, and sends telephone-event packets every 20 ms. It
  returns `invalid_state` if telephone-event wasn't negotiated.
- `method: info` sends one SIP INFO (`application/dtmf-relay`) per digit in
  the background. It works only on answered calls. If the far end rejects an
  INFO, `media.dtmf_tx` carries `error`.
- Received telephone-events and INFOs (`application/dtmf-relay` or
  `application/dtmf`) produce `media.dtmf_rx`. INFOs with other content types
  are delivered as `call.request` events awaiting `call.respond`.

Recordings and downlink audio use the call's sample rate: 8 kHz for G.711,
16 kHz for G.722. Assets keep the rate they were uploaded with and are
converted on playback.

## 5. Events

Every event is a JSON object with these common fields:
- `type`
- `seq`: increases within the session
- `ts_ns`: when the fact happened, in ns since session start
- `call_id`: only on call events

| type | Key fields |
|---|---|
| `events.gap` | `from`, `to`: sequence numbers skipped because the subscriber fell too far behind. The full log is available over REST. |
| `number.reserved` | the reservation |
| `number.released` | `number`, `reason`: `requested`, `expired`, `session_closed` or `max_calls` |
| `registration.active` | `id`, `aor`, `registrar`, `contact_user`, `transport`, `expires`, `expires_at` |
| `registration.failed` | `id`, `aor`, `code`, `reason`, `error`: a background renewal failed (retrying) |
| `registration.ended` | `id`, `aor`, `reason`: `requested` or `session_closed` |
| `call.incoming` | `id`, `direction`, `number`, `attempt`, `from`, `to`, `request_uri`, `sip_call_id`, `source`, `transport`, `headers`, `codecs` |
| `call.dialing` | the same call information as `call.incoming`, with `direction: outbound` |
| `call.progress` | `code`, `reason`: a 1xx received on an outbound call |
| `call.early_media` | the same as `call.answered`; media started before the answer |
| `call.answered` | `codec` (`PCMA`, `PCMU` or `G722`), `local_media`, `remote_media`, `srtp` (whether media is encrypted) |
| `call.reoffer` | `method` (`INVITE` or `UPDATE`), `accepted`, `direction` (`sendrecv`, `sendonly`, `recvonly`, `inactive`), `reason` (when refused) |
| `call.refer` | `refer_to`, `headers`: inbound in-dialog `REFER` (replied 202 Accepted) |
| `call.request` | `request_id`, `method`, `headers`, `content_type`, `body`: inbound in-dialog SIP request awaiting `call.respond` |
| `call.ended` | `cause`; `code` and `reason` (the final response status and reason phrase of an unanswered call: sent by the platform for inbound calls, received for outbound); `duration_ns`; `stats` |
| `sip.rx`, `sip.tx` | `transport`, `remote`, `message` (the raw message) |
| `media.first_rx`, `media.first_tx` | `remote`: time and source of the first RTP packet |
| `media.mark` | `name`; `ts_ns` is when the marked audio was actually sent |
| `media.speech_start`, `media.speech_stop` | `level_dbfs`; `ts_ns` is the start or end of speech |
| `media.stats` | Received: `rx_packets`, `rx_lost`, `rx_reordered`, `rx_duplicates`, `rx_jitter_ms`. Sent: `tx_packets`, `tx_filled`, `dropped`. From the far end's RTCP receiver reports: `rtcp_reports`, `tx_lost`, `tx_loss_fraction`, `tx_jitter_ms`, `rtt_ms`, meaningless while `rtcp_reports` is 0. |
| `media.dtmf_rx`, `media.dtmf_tx` | `digit`, `duration_ns`, `method` (`rfc4733` or `info`), `error` (rejected INFO). `ts_ns` is when the digit started; received digits are reported when they end. |
| `media.underrun` | the uplink queue just ran dry; silence follows |
| `media.timeout` | `silence_ns`; reported once per stretch without RTP |
| `media.play_done` | `asset_id` |
| `recording.ready` | `recording_id`, `duration_ns` |

`call.ended.cause` is one of:
- `local_hangup`, `remote_hangup`, `remote_cancel`
- `rejected`, `no_answer`, `unattended`
- `session_closed`, `shutdown`, `max_duration`, `error`

## 6. REST

Every endpoint requires the Bearer token and returns only data owned by that
token's owner. Response types are in [pkg/api](../pkg/api).

| Endpoint | Purpose |
|---|---|
| `GET /v1/ws` | open a WebSocket session |
| `GET /v1/numbers` | numbers currently held |
| `GET /v1/calls?number=&limit=` | call history, newest first |
| `GET /v1/calls/{id}` | summary of one call |
| `GET /v1/calls/{id}/events` | the call's full event log, in the WebSocket event format |
| `POST /v1/assets?name=` | upload a playback asset: mono 8 or 16 kHz PCM16 WAV, up to 16 MB |
| `GET /v1/assets`, `DELETE /v1/assets/{id}` | list and delete assets |
| `GET /v1/recordings/{id}` | download a recording as WAV |
| `POST /v1/recordings/{id}/retain` | `{"retention": "48h"}`: keep it at least this long from now |

The admin port listens separately and should be bound to a private address:
- `/healthz`
- `/readyz`: 200 once the SIP listeners are up
- `/version`
- `/metrics`: Prometheus text format

## 7. Out of scope

- Domain concepts: test cases, assertions, pass or fail, identifiers of the
  system under test.
- Crafting arbitrary messages outside a dialog, as for fuzzing. If it comes, it
  will be a separately authorized admin feature.
- Dialing anywhere: `call.dial` reaches only the token's `dial_targets`.

## 8. JSON text protocol (`sipstage.v1.json`)

Connecting with `Sec-WebSocket-Protocol: sipstage.v1.json` carries the same
commands, acknowledgements, errors, events and audio over UTF-8 WebSocket text
frames without binary headers:

- **Commands (consumer → platform):** the same JSON object as section 3
  (`{"id": "...", "type": "...", "call_id": "...", "params": {...}}`).
- **Events and `ack` (platform → consumer):** the same JSON objects as
  sections 3 and 5 (`{"type": "ack", ...}` or `{"type": "<event>", ...}`).
- **Errors (platform → consumer):**
  `{"type": "error", "id": "...", "code": "...", "message": "..."}`.
- **Audio (both directions):**
  ```json
  {
    "type": "media.audio",
    "ts_ns": 1830000000,
    "rtp_ts": 160,
    "seq": 1,
    "flags": 0,
    "format": "pcm8k",
    "data": "<base64>"
  }
  ```
  On uplink, only `type`, `format` and `data` are required. Binary frames are
  rejected on `sipstage.v1.json` connections.
