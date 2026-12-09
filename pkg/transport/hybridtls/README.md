# hybridtls — failure handling for postfiatd's transport stack

Prototype of a failure-handling layer for postfiatd's transport stack.
It wraps a TLS client, distinguishes TLS-level failures from
transport-level failures, applies a transport-appropriate retry policy
to each, and emits a structured decision-log event for every
connection attempt.

## Run

```sh
cd pkg/transport/hybridtls
go test ./...
```

Standard library only; no external dependencies. The package has its
own `go.mod` because postfiatd is a C++ codebase with no Go module at
the repository root.

## Failure classification

| Class | What it means | Examples | Retry policy | Next action |
|---|---|---|---|---|
| `transport` | The peer could not be reached at all | DNS failure, connection refused, connection reset before any TLS bytes, unreachable network | Retry up to 3 times, exponential backoff (100 ms base, ×2 per retry, capped at 5 s) | `retry`, then `give_up` |
| `tls` | The TLS handshake or certificate verification failed | Handshake alert, protocol/version mismatch, malformed record, unknown-authority / expired / hostname-mismatch certificate | No retry (fail fast — the failure is deterministic for this peer and configuration) | `give_up` |
| `timeout` | A deadline expired before the attempt finished | Dial timeout, handshake timeout, caller context deadline | Retry once, 100 ms backoff (per-attempt deadlines only — see below) | `retry`, then `give_up` |
| `application` | The TLS handshake succeeded but the application-level peer check failed | Peer public-key mismatch, protocol-upgrade rejection | No retry (the peer itself is unacceptable) | `give_up` |

Classification precedence is: (1) a deadline
(`context.DeadlineExceeded`, or a network error reporting a timeout)
is always `timeout` — even at the verify stage; (2) any other
failure at the verify stage is `application`, whatever the shape of
its error, because the application hook rejected the peer; (3)
TLS-specific error types (`tls.RecordHeaderError`,
`tls.CertificateVerificationError`, `x509` errors, `tls:`/`x509:`
handshake messages, EOF mid-handshake) are `tls`; (4) network
errors (`net.OpError`, `net.DNSError`, EOF at dial) are `transport`;
(5) anything else falls back to the stage: dial/I/O to transport,
handshake to TLS, verify to application.

### Per-attempt vs caller deadlines

Each attempt may carry its own deadline (`Connector.AttemptTimeout`),
analogous to `ConnectAttempt`'s 15 s timer
(`ConnectAttempt.cpp:124`) — analogous, not identical: the C++
timer is armed per stage (after connect, and again before the
application write) while this is one budget per attempt from dial.
A per-attempt timeout is retried, because the next attempt gets a
fresh deadline. If the *caller's* context deadline expires instead,
no retry is attempted — retrying under an expired context cannot
succeed.

### Per-class retry budgets

Retry budgets are per failure class, not global. A transport retry
does not consume the timeout budget, and the backoff exponent counts
retries of the same class only: transport → timeout → transport
backs off 100 ms, 100 ms, 200 ms. A retry decision records the
intended action; if the caller cancels during the backoff, a
termination event follows (class `timeout`, action `give_up`)
recording that the retry never ran.

## Decision log

One JSON object per connection attempt, written by `JSONLogger`:

```json
{"timestamp":"2026-12-10T00:00:00Z","host":"192.0.2.10","port":51235,"stage":"handshake","failure_class":"tls","retry_count":0,"next_action":"give_up","error":"tls: first record does not look like a TLS handshake"}
```

Required fields on every failure event: `host`, `port`,
`failure_class`, `retry_count`, `next_action`. A success event
omits `failure_class` (absent, not empty) and has `next_action`
`"succeed"`.

## Hybrid KEM handshake model (X25519MLKEM768)

`hybridkem.go` models the key-exchange step of a hybrid TLS
handshake: X25519 combined with ML-KEM-768. `RunHybridHandshake`
runs one modeled handshake (server ML-KEM-768 keypair + X25519
keypair, client encapsulation + X25519 agreement, key-confirmation
tag over the transcript) and logs one structured decision event for
the run. The key derivation is a model simplification (SHA-256 over
the concatenated shared secrets, HMAC for the tag), not the TLS 1.3
HKDF schedule; what it preserves exactly is the failure semantics
that decide classification.

The case that matters is the tampered ciphertext
(`TamperMLKEMCiphertext`, test `TestHybridKEMTamperedCiphertext`):
flipping one bit in the ML-KEM ciphertext does NOT make
decapsulation fail. ML-KEM uses implicit rejection: decapsulation of
a well-formed but tampered ciphertext returns a pseudorandom shared
secret with a nil error, so there is no decapsulation error and no
parse error to catch. The mismatch only surfaces when the two sides
compare key-confirmation tags — the server derived a different
secret, so the tag does not match. The failure is therefore detected
at key confirmation, at the handshake stage, classified `tls`, action
`give_up` (fail fast). The contrast is `TruncateCiphertext`: a
malformed (shortened) ciphertext fails AT decapsulation with
`mlkem: invalid ciphertext length` — a decapsulation/parse failure,
never a key-confirmation failure. Tampering with the X25519 public
key or with the tag itself likewise fails at key confirmation, with
no decapsulation error. (A tag mismatch alone does not prove the
secrets differ: a corrupted tag mismatches with agreeing secrets.)

Requires Go 1.24 or later (`crypto/mlkem` was added in Go 1.24).

Run it: `go test -run TestHybridKEM -v ./...`

## How it maps to postfiatd

The `Client` interface models the stages of postfiatd's outbound
connection attempt, `ConnectAttempt` (pinned postfiatd commit
`24c5487d`):

| Prototype stage | postfiatd site |
|---|---|
| dial (`StageDial`) | `ConnectAttempt::run` → `async_connect` (`src/xrpld/overlay/detail/ConnectAttempt.cpp:81`) |
| TLS handshake (`StageHandshake`) | `onConnect` → `async_handshake` (`ConnectAttempt.cpp:174-176`); failure → `fail("onHandshake", ec)` (`ConnectAttempt.cpp:196`) |
| application verify (`StageVerify`) | `onHandshake` → `makeSharedValue` + `verifyHandshake` (`ConnectAttempt.cpp:203, 353-359`); the application-level response check `processResponse` is defined at `ConnectAttempt.cpp:292` and reached through `onRead` (`ConnectAttempt.cpp:272`) |
| timeout | 15 s timer, `fail("Timeout")` (`ConnectAttempt.cpp:124, 155`) |

Today `ConnectAttempt::fail(name, ec)` only logs and closes the
attempt (`ConnectAttempt.cpp:114-118`): no classification, no retry,
no structured decision record. This package is the layer that would
sit around that client and supply all three.

## Caveats (read before integrating)

1. **postfiatd has no Go TLS client.** postfiatd is a C++ codebase
   (CMake/conan, `src/libxrpl`, `src/xrpld`); it contains zero Go
   files and no `pkg/transport`. This prototype therefore wraps a
   `Client` interface modeled on `ConnectAttempt`'s stages, not a
   live in-repo Go client. Production integration would bind the
   interface to the C++ client (or a Go port of it). The `TLSClient`
   in this package is a standard-library Go TLS client used for the
   prototype and its tests.
2. **Not wired into the build.** The package is self-contained
   under `pkg/transport/hybridtls` with its own `go.mod`. It is not
   referenced by postfiatd's CMake build; `go test` runs from the
   package directory (see Run above).
3. **Certificate verification diverges from postfiatd.**
   `ConnectAttempt` sets `verify_none` on the TLS stream
   (`ConnectAttempt.cpp:175`): postfiatd does not verify the peer
   certificate at the TLS layer and instead verifies the peer's
   public key at the application layer (`verifyHandshake`). This
   prototype defaults to verifying certificates; set
   `InsecureSkipVerify` only to reproduce postfiatd's TLS-layer
   behavior, and prefer the `Verify` hook for application-level
   peer checks.
4. **Scope is intentionally small.** The prototype covers one
   connection attempt (dial → handshake → verify) and its retry /
   logging policy. It does not change postfiatd's broader transport,
   networking, or consensus code.
