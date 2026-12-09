// Package hybridtls prototypes a failure-handling layer for postfiatd's
// transport stack.
//
// It distinguishes TLS-level failures from transport-level failures,
// applies a transport-appropriate retry policy to each, and emits a
// structured decision-log event for every connection attempt.
//
// The package is intentionally small and self-contained (standard library
// only). See README.md for the classification scheme, the retry policy,
// and the important caveat: postfiatd itself is a C++ codebase with no Go
// TLS client, so the Client interface here is modeled on the stages of
// postfiatd's C++ outbound connection attempt
// (src/xrpld/overlay/detail/ConnectAttempt.cpp, pinned commit 24c5487d),
// not bound to a live in-repo Go client.
package hybridtls

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"time"
)

// FailureClass is the category a connection failure belongs to.
type FailureClass string

const (
	// FailureTransport covers failures to reach the peer at all: DNS
	// failure, connection refused, connection reset before any TLS
	// bytes, unreachable network. These are usually transient.
	FailureTransport FailureClass = "transport"
	// FailureTLS covers failures inside the TLS handshake or in
	// certificate verification: handshake alerts, protocol/version
	// mismatch, malformed records, unknown-authority or expired
	// certificates. These are deterministic for a given peer and
	// configuration, so retrying the same attempt does not help.
	FailureTLS FailureClass = "tls"
	// FailureTimeout covers a deadline expiring before the attempt
	// finished (dial timeout, handshake timeout, or the caller's
	// context deadline). It is neither a transport refusal nor a TLS
	// rejection.
	FailureTimeout FailureClass = "timeout"
	// FailureApplication covers a failure at the application
	// verification step after the TLS handshake succeeded — the
	// analogue of postfiatd's verifyHandshake / processResponse stage
	// (ConnectAttempt.cpp, verifyHandshake), where the peer's
	// identity or protocol upgrade is checked.
	FailureApplication FailureClass = "application"
)

// Stage is the connection stage at which a failure occurred. It mirrors
// the stages of ConnectAttempt: dial (run/async_connect), TLS handshake
// (async_handshake), application verification (verifyHandshake /
// processResponse), and I/O after the handshake.
type Stage string

const (
	StageDial      Stage = "dial"
	StageHandshake Stage = "handshake"
	StageVerify    Stage = "verify"
	StageIO        Stage = "io"
	StageUnknown   Stage = "unknown"
)

// Action is what the connector decided to do after a failure.
type Action string

const (
	// ActionRetry means the attempt will be tried again after a
	// backoff delay.
	ActionRetry Action = "retry"
	// ActionGiveUp means no further attempt will be made for this
	// connection.
	ActionGiveUp Action = "give_up"
	// ActionSucceed means the connection was established (used on
	// success decisions, which carry no failure class).
	ActionSucceed Action = "succeed"
)

// Client is the TLS client the connector wraps. Connect establishes one
// connection: dial the peer, then perform the TLS handshake. An
// implementation reports the stage at which it failed by returning a
// *StageError, or simply returns the raw error and lets Classify infer
// the stage from the error type.
//
// The interface is modeled on ConnectAttempt (ConnectAttempt.cpp): run()
// dials (async_connect, line 81), onConnect starts the TLS handshake
// (async_handshake, line 176), and onHandshake hands the established
// stream to the application verification step.
type Client interface {
	Connect(ctx context.Context, network, address string) (net.Conn, error)
}

// StageError wraps an error with the stage that produced it, so the
// classifier does not have to guess from the error type alone.
type StageError struct {
	Stage Stage
	Err   error
}

func (e *StageError) Error() string {
	return fmt.Sprintf("%s: %v", e.Stage, e.Err)
}

// Unwrap returns the wrapped error.
func (e *StageError) Unwrap() error { return e.Err }

// TLSClient is a Client built on the standard library. It dials with a
// net.Dialer (the transport stage) and then runs the TLS handshake
// explicitly (the TLS stage), so a failure can be attributed to the
// stage that produced it. This two-step split mirrors ConnectAttempt's
// onConnect (dial) followed by onHandshake (TLS handshake).
//
// Verify, when non-nil, runs after a successful handshake and models
// postfiatd's application-level peer verification (verifyHandshake in
// ConnectAttempt.cpp): it checks the peer at the application layer
// rather than at the TLS layer. A Verify failure is classified as
// FailureApplication, unless it is a deadline (a deadline is always
// FailureTimeout, even at the verify stage).
//
// Note the divergence from postfiatd: ConnectAttempt sets
// verify_none on the TLS stream (ConnectAttempt.cpp, line 175) —
// postfiatd does not verify the peer certificate at the TLS layer and
// instead verifies the peer's public key at the application layer.
// TLSClient defaults to verifying certificates (InsecureSkipVerify
// false); set InsecureSkipVerify only to reproduce postfiatd's
// TLS-layer behavior, and prefer Verify for application checks.
type TLSClient struct {
	Dialer    *net.Dialer
	TLSConfig *tls.Config
	// Verify, when non-nil, is called after a successful handshake
	// with the attempt context. Its error is reported at
	// StageVerify. The hook must respect ctx (return when it is
	// done): the attempt deadline bounds the hook, and a hook that
	// blocks forever can outlive the attempt.
	Verify func(ctx context.Context, conn net.Conn) error
}

// Connect dials and handshakes. On failure it returns a *StageError
// naming the stage that failed.
//
// The TLS configuration is cloned, and when it carries no ServerName
// (and verification is on) the name is derived from the destination
// host: unlike tls.Dial, tls.Client does not infer it, and a bare
// &tls.Config{} can never complete a verifying handshake.
func (c *TLSClient) Connect(ctx context.Context, network, address string) (net.Conn, error) {
	dialer := c.Dialer
	if dialer == nil {
		dialer = &net.Dialer{}
	}
	raw, err := dialer.DialContext(ctx, network, address)
	if err != nil {
		return nil, &StageError{Stage: StageDial, Err: err}
	}
	cfg := c.TLSConfig
	if cfg == nil {
		cfg = &tls.Config{}
	} else {
		cfg = cfg.Clone()
	}
	if cfg.ServerName == "" && !cfg.InsecureSkipVerify {
		if host, _, err := net.SplitHostPort(address); err == nil {
			cfg.ServerName = host
		}
	}
	tlsConn := tls.Client(raw, cfg)
	if err := tlsConn.HandshakeContext(ctx); err != nil {
		raw.Close()
		return nil, &StageError{Stage: StageHandshake, Err: err}
	}
	if c.Verify != nil {
		if err := c.Verify(ctx, tlsConn); err != nil {
			tlsConn.Close()
			return nil, &StageError{Stage: StageVerify, Err: err}
		}
	}
	return tlsConn, nil
}

// Classify maps an error to a FailureClass, using the stage when the
// error type alone is ambiguous.
//
// Precedence: a deadline (context.DeadlineExceeded, or a network
// error reporting a timeout) is always FailureTimeout. A failure at
// the verify stage is always FailureApplication, unless it is a
// deadline: the application hook rejected the peer, whatever the
// shape of its error. Then TLS-specific error types (record-header
// errors, handshake alerts, certificate errors) are FailureTLS.
// Dial errors (refused, reset, unreachable, DNS) are
// FailureTransport. Anything else falls back to the stage:
// dial/io to transport, handshake to TLS, verify to application.
//
// The record-header and x509 errors are matched in both their value
// and pointer forms: the standard library returns the record-header
// and x509 errors as values and the certificate verification error
// as a pointer, and a caller-supplied Client may return either form.
func Classify(err error, stage Stage) FailureClass {
	if err == nil {
		return ""
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) {
		return FailureTimeout
	}
	var nerr net.Error
	if errors.As(err, &nerr) && nerr.Timeout() {
		return FailureTimeout
	}
	if errors.Is(err, context.Canceled) {
		return FailureTimeout
	}

	// The verify stage is fail-fast application: any non-timeout
	// rejection by the application hook is an application failure,
	// even if the hook's error happens to look like a network error.
	if stage == StageVerify {
		return FailureApplication
	}

	// TLS-specific error types.
	var recordErr tls.RecordHeaderError
	if errors.As(err, &recordErr) {
		return FailureTLS
	}
	var recordErrPtr *tls.RecordHeaderError
	if errors.As(err, &recordErrPtr) {
		return FailureTLS
	}
	var certErr *tls.CertificateVerificationError
	if errors.As(err, &certErr) {
		return FailureTLS
	}
	var certInvalid x509.CertificateInvalidError
	if errors.As(err, &certInvalid) {
		return FailureTLS
	}
	var certInvalidPtr *x509.CertificateInvalidError
	if errors.As(err, &certInvalidPtr) {
		return FailureTLS
	}
	var hostnameErr x509.HostnameError
	if errors.As(err, &hostnameErr) {
		return FailureTLS
	}
	var hostnameErrPtr *x509.HostnameError
	if errors.As(err, &hostnameErrPtr) {
		return FailureTLS
	}
	var unknownAuthority x509.UnknownAuthorityError
	if errors.As(err, &unknownAuthority) {
		return FailureTLS
	}
	var unknownAuthorityPtr *x509.UnknownAuthorityError
	if errors.As(err, &unknownAuthorityPtr) {
		return FailureTLS
	}
	// crypto/tls handshake errors carry a "tls:" prefix; an x509
	// failure that reaches us as a plain error string still names
	// itself.
	msg := err.Error()
	if stage == StageHandshake && (strings.Contains(msg, "tls:") || strings.Contains(msg, "x509:")) {
		return FailureTLS
	}
	if stage == StageHandshake && (errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)) {
		// The peer closed or sent non-TLS bytes mid-handshake.
		return FailureTLS
	}

	// Transport errors.
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return FailureTransport
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return FailureTransport
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		if stage == StageDial {
			return FailureTransport
		}
	}

	// Stage fallback.
	switch stage {
	case StageDial, StageIO:
		return FailureTransport
	case StageHandshake:
		return FailureTLS
	case StageVerify:
		return FailureApplication
	default:
		return FailureTransport
	}
}

// ClassifyError unwraps a *StageError (when present) and classifies the
// inner error at the wrapped stage; otherwise it classifies the error
// at the given stage.
func ClassifyError(err error, stage Stage) FailureClass {
	var stageErr *StageError
	if errors.As(err, &stageErr) {
		return Classify(stageErr.Err, stageErr.Stage)
	}
	return Classify(err, stage)
}

// RetryPolicy is the retry policy per failure class. All durations
// must be non-negative; a negative duration is treated as zero (no
// backoff). TLS and application failures are never retried: a TLS
// failure is deterministic for the peer and configuration, and an
// application verification failure means the peer itself is
// unacceptable.
type RetryPolicy struct {
	// MaxTransportRetries is how many times a transport failure is
	// retried after the first attempt (default 3).
	MaxTransportRetries int
	// TransportBackoff is the base backoff for transport retries
	// (default 100ms). The delay before retry n is
	// TransportBackoff * 2^n, capped at MaxBackoff.
	TransportBackoff time.Duration
	// MaxTimeoutRetries is how many times a timeout is retried after
	// the first attempt (default 1).
	MaxTimeoutRetries int
	// TimeoutBackoff is the base backoff for timeout retries
	// (default 100ms).
	TimeoutBackoff time.Duration
	// MaxBackoff caps any single backoff delay (default 5s).
	MaxBackoff time.Duration
}

// DefaultRetryPolicy returns the documented default policy.
func DefaultRetryPolicy() RetryPolicy {
	return RetryPolicy{
		MaxTransportRetries: 3,
		TransportBackoff:    100 * time.Millisecond,
		MaxTimeoutRetries:   1,
		TimeoutBackoff:      100 * time.Millisecond,
		MaxBackoff:          5 * time.Second,
	}
}

// maxRetries returns how many retries the class gets.
func (p RetryPolicy) maxRetries(class FailureClass) int {
	switch class {
	case FailureTransport:
		return p.MaxTransportRetries
	case FailureTimeout:
		return p.MaxTimeoutRetries
	default:
		return 0
	}
}

// backoff returns the delay before retry number n (0-based) for the
// class, or 0 when the class is not retried.
func (p RetryPolicy) backoff(class FailureClass, n int) time.Duration {
	var base time.Duration
	switch class {
	case FailureTransport:
		base = p.TransportBackoff
	case FailureTimeout:
		base = p.TimeoutBackoff
	default:
		return 0
	}
	// A non-positive base means no backoff; a negative configured
	// duration never delays a retry.
	if base <= 0 {
		return 0
	}
	d := base
	for i := 0; i < n; i++ {
		// Saturate before doubling so a large configured base
		// cannot overflow the duration.
		if d > p.MaxBackoff/2 {
			return p.MaxBackoff
		}
		d *= 2
	}
	if d > p.MaxBackoff {
		return p.MaxBackoff
	}
	return d
}

// Decision is one structured decision-log event for a connection
// attempt. It carries exactly the fields the task requires — host,
// port, failure class, retry count, next action — plus the stage, the
// error text, and a timestamp. A success decision has an empty
// FailureClass and NextAction ActionSucceed.
type Decision struct {
	Timestamp    time.Time    `json:"timestamp"`
	Host         string       `json:"host"`
	Port         int          `json:"port"`
	Stage        Stage        `json:"stage"`
	FailureClass FailureClass `json:"failure_class,omitempty"`
	RetryCount   int          `json:"retry_count"`
	NextAction   Action       `json:"next_action"`
	Error        string       `json:"error,omitempty"`
}

// Logger receives decision-log events.
type Logger interface {
	Log(d Decision)
}

// JSONLogger writes one JSON object per line to its writer. It is safe
// for concurrent use.
type JSONLogger struct {
	mu sync.Mutex
	w  io.Writer
}

// NewJSONLogger returns a Logger writing JSON lines to w.
func NewJSONLogger(w io.Writer) *JSONLogger { return &JSONLogger{w: w} }

// Log writes the decision as one JSON line.
func (l *JSONLogger) Log(d Decision) {
	l.mu.Lock()
	defer l.mu.Unlock()
	enc := json.NewEncoder(l.w)
	_ = enc.Encode(d)
}

// NopLogger discards decisions.
type NopLogger struct{}

// Log discards the decision.
func (NopLogger) Log(Decision) {}

// ClassifiedError is the error returned when the connector gives up.
// It carries the failure class, the stage, and how many attempts were
// made, and unwraps to the last underlying error.
type ClassifiedError struct {
	Class    FailureClass
	Stage    Stage
	Attempts int
	Err      error
}

func (e *ClassifiedError) Error() string {
	return fmt.Sprintf("hybridtls: %s failure at %s after %d attempt(s): %v", e.Class, e.Stage, e.Attempts, e.Err)
}

// Unwrap returns the last underlying error.
func (e *ClassifiedError) Unwrap() error { return e.Err }

// Connector wraps a Client with failure classification, per-class
// retry, and a structured decision log. It is the failure-handling
// layer: the wrapped client performs the connection, and the connector
// decides what a failure means and what to do next.
//
// This mirrors what ConnectAttempt lacks: today fail(name, ec) only
// logs and closes (ConnectAttempt.cpp, lines 114-118). The connector
// instead classifies the failure, records a decision, and retries
// when the class allows it.
type Connector struct {
	Client Client
	Policy RetryPolicy
	Logger Logger
	// Sleep pauses between retries; defaults to a context-aware
	// sleep that returns early when ctx is done. It reports
	// ctx.Err() when the pause was interrupted. Tests replace it
	// to avoid waiting out real backoffs.
	Sleep func(ctx context.Context, d time.Duration) error
	// Clock reports the current time for decision timestamps;
	// defaults to time.Now.
	Clock func() time.Time
	// AttemptTimeout, when greater than zero, caps each individual
	// attempt, analogous to ConnectAttempt's 15 s timer
	// (ConnectAttempt.cpp, line 124) — analogous, not identical:
	// the C++ timer is armed per stage (after connect, before the
	// application write) while this is one budget per attempt from
	// dial. A per-attempt timeout is classified Timeout and
	// retried per policy, because the next attempt gets a fresh
	// deadline. The caller's context still bounds the whole
	// Connect call: once it expires, no further attempt is made.
	// The cap is cooperative for the Verify hook: the hook receives
	// the attempt context and must respect it — a hook that blocks
	// forever without watching ctx can outlive the attempt, since
	// Go cannot forcibly interrupt arbitrary callback execution.
	AttemptTimeout time.Duration
}

// defaultSleep waits d or until ctx is done, whichever comes first.
func defaultSleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (c *Connector) sleep(ctx context.Context, d time.Duration) error {
	if c.Sleep != nil {
		return c.Sleep(ctx, d)
	}
	return defaultSleep(ctx, d)
}

func (c *Connector) now() time.Time {
	if c.Clock != nil {
		return c.Clock()
	}
	return time.Now()
}

func (c *Connector) log(d Decision) {
	if c.Logger != nil {
		c.Logger.Log(d)
	}
}

// Connect attempts the connection, retrying per the policy. host and
// port are recorded in every decision-log event. On success it returns
// the established connection (the caller owns it). On giving up it
// returns a *ClassifiedError describing the last failure.
//
// Retry budgets are per failure class: a transport retry does not
// consume the timeout budget, and the backoff exponent counts retries
// of the same class. A retry decision records the intended action; if
// the caller cancels during the backoff, a termination event follows
// (class timeout, action give_up) recording that the retry never ran.
func (c *Connector) Connect(ctx context.Context, host string, port int) (net.Conn, error) {
	policy := c.Policy
	address := net.JoinHostPort(host, fmt.Sprintf("%d", port))
	attempt := 0
	// retried counts retries already spent per failure class.
	retried := map[FailureClass]int{}
	for {
		attemptCtx := ctx
		var cancel context.CancelFunc
		if c.AttemptTimeout > 0 {
			attemptCtx, cancel = context.WithTimeout(ctx, c.AttemptTimeout)
		}
		conn, err := c.Client.Connect(attemptCtx, "tcp", address)
		if cancel != nil {
			cancel()
		}
		if err == nil {
			c.log(Decision{
				Timestamp:  c.now(),
				Host:       host,
				Port:       port,
				Stage:      StageUnknown,
				RetryCount: attempt,
				NextAction: ActionSucceed,
			})
			return conn, nil
		}
		stage := StageUnknown
		var stageErr *StageError
		if errors.As(err, &stageErr) {
			stage = stageErr.Stage
		}
		class := ClassifyError(err, stage)
		if retried[class] < policy.maxRetries(class) && ctx.Err() == nil {
			delay := policy.backoff(class, retried[class])
			c.log(Decision{
				Timestamp:    c.now(),
				Host:         host,
				Port:         port,
				Stage:        stage,
				FailureClass: class,
				RetryCount:   attempt,
				NextAction:   ActionRetry,
				Error:        err.Error(),
			})
			if err := c.sleep(ctx, delay); err != nil {
				// The caller gave up during backoff. The retry
				// decision above recorded the intended action;
				// this termination event records what actually
				// happened: the retry never ran.
				c.log(Decision{
					Timestamp:    c.now(),
					Host:         host,
					Port:         port,
					Stage:        stage,
					FailureClass: FailureTimeout,
					RetryCount:   attempt,
					NextAction:   ActionGiveUp,
					Error:        err.Error(),
				})
				return nil, &ClassifiedError{Class: FailureTimeout, Stage: stage, Attempts: attempt + 1, Err: err}
			}
			retried[class]++
			attempt++
			continue
		}
		c.log(Decision{
			Timestamp:    c.now(),
			Host:         host,
			Port:         port,
			Stage:        stage,
			FailureClass: class,
			RetryCount:   attempt,
			NextAction:   ActionGiveUp,
			Error:        err.Error(),
		})
		return nil, &ClassifiedError{Class: class, Stage: stage, Attempts: attempt + 1, Err: err}
	}
}
