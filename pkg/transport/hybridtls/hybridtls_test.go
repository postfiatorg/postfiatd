package hybridtls

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// sliceLogger captures decisions for assertions.
type sliceLogger struct {
	mu        sync.Mutex
	decisions []Decision
}

func (l *sliceLogger) Log(d Decision) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.decisions = append(l.decisions, d)
}

func (l *sliceLogger) all() []Decision {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]Decision, len(l.decisions))
	copy(out, l.decisions)
	return out
}

// recordingSleep records backoff delays instead of sleeping. It
// honors the caller's context like the default sleep: it returns
// ctx.Err() when the context is already done.
type recordingSleep struct {
	mu     sync.Mutex
	delays []time.Duration
}

func (s *recordingSleep) sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.delays = append(s.delays, d)
	return nil
}

func (s *recordingSleep) all() []time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]time.Duration, len(s.delays))
	copy(out, s.delays)
	return out
}

func closedPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	return port
}

// garbageServer accepts connections and immediately sends non-TLS bytes,
// so the client's handshake fails with a record-header error.
func garbageServer(t *testing.T) (addr string, closeFn func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	done := make(chan struct{})
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			_, _ = conn.Write([]byte("NOT TLS AT ALL\r\n\r\n"))
			conn.Close()
		}
	}()
	return ln.Addr().String(), func() {
		ln.Close()
		close(done)
	}
}

// silentServer accepts connections and never speaks, so a handshake
// against it only ends on the caller's deadline. Accepted connections
// are tracked and closed by closeFn, so the test leaves no open
// sockets behind. Cleanup is deterministic: closeFn closes the
// listener, marks the server closed (any connection accepted in the
// window is closed immediately instead of tracked), joins the accept
// loop so no further registration can happen, and only then drains
// the tracked list.
func silentServer(t *testing.T) (addr string, closeFn func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	var mu sync.Mutex
	var conns []net.Conn
	closed := false
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			if closed {
				// Shutdown already began: never track it, close
				// it here so it cannot outlive cleanup.
				mu.Unlock()
				conn.Close()
				continue
			}
			conns = append(conns, conn)
			mu.Unlock()
			// Hold the connection open without sending anything.
			go func(c net.Conn) {
				buf := make([]byte, 1)
				_, _ = c.Read(buf)
			}(conn)
		}
	}()
	return ln.Addr().String(), func() {
		ln.Close()
		mu.Lock()
		closed = true
		mu.Unlock()
		<-done // join the accept loop: no registration after this
		mu.Lock()
		defer mu.Unlock()
		for _, c := range conns {
			c.Close()
		}
	}
}

func splitHostPort(t *testing.T, addr string) (string, int) {
	t.Helper()
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatalf("SplitHostPort(%q): %v", addr, err)
	}
	var port int
	if _, err := fmt.Sscanf(portStr, "%d", &port); err != nil {
		t.Fatalf("port %q: %v", portStr, err)
	}
	return host, port
}

func testConnector(client Client) (*Connector, *sliceLogger, *recordingSleep) {
	lg := &sliceLogger{}
	sl := &recordingSleep{}
	return &Connector{
		Client: client,
		Policy: DefaultRetryPolicy(),
		Logger: lg,
		Sleep:  sl.sleep,
	}, lg, sl
}

// TestHandshakeFailure_TLS: the peer speaks plain TCP, so the TLS
// handshake fails. The failure must be classified TLS and must not be
// retried.
func TestHandshakeFailure_TLS(t *testing.T) {
	addr, closeFn := garbageServer(t)
	defer closeFn()
	host, port := splitHostPort(t, addr)

	client := &TLSClient{TLSConfig: &tls.Config{ServerName: "localhost"}}
	conn, lg, _ := testConnector(client)
	c, err := conn.Connect(context.Background(), host, port)
	if err == nil {
		c.Close()
		t.Fatal("expected a handshake failure, got a connection")
	}
	var cerr *ClassifiedError
	if !errors.As(err, &cerr) {
		t.Fatalf("expected *ClassifiedError, got %T: %v", err, err)
	}
	if cerr.Class != FailureTLS {
		t.Fatalf("class = %q, want %q (err: %v)", cerr.Class, FailureTLS, err)
	}
	if cerr.Attempts != 1 {
		t.Fatalf("attempts = %d, want 1 (TLS failures are not retried)", cerr.Attempts)
	}
	decisions := lg.all()
	if len(decisions) != 1 {
		t.Fatalf("logged %d decisions, want 1", len(decisions))
	}
	d := decisions[0]
	if d.FailureClass != FailureTLS || d.NextAction != ActionGiveUp || d.RetryCount != 0 {
		t.Fatalf("decision = %+v, want class=tls action=give_up retry_count=0", d)
	}
	if d.Host != host || d.Port != port {
		t.Fatalf("decision host/port = %s/%d, want %s/%d", d.Host, d.Port, host, port)
	}
}

// TestTransportFailure_ConnectionRefused: nothing listens, so dialing
// fails at the transport stage. The failure must be classified
// transport and retried per policy with exponential backoff.
func TestTransportFailure_ConnectionRefused(t *testing.T) {
	port := closedPort(t)
	host := "127.0.0.1"

	client := &TLSClient{TLSConfig: &tls.Config{ServerName: "localhost"}}
	conn, lg, sl := testConnector(client)
	_, err := conn.Connect(context.Background(), host, port)
	if err == nil {
		t.Fatal("expected a connection-refused failure")
	}
	var cerr *ClassifiedError
	if !errors.As(err, &cerr) {
		t.Fatalf("expected *ClassifiedError, got %T: %v", err, err)
	}
	if cerr.Class != FailureTransport {
		t.Fatalf("class = %q, want %q (err: %v)", cerr.Class, FailureTransport, err)
	}
	wantAttempts := DefaultRetryPolicy().MaxTransportRetries + 1
	if cerr.Attempts != wantAttempts {
		t.Fatalf("attempts = %d, want %d", cerr.Attempts, wantAttempts)
	}
	decisions := lg.all()
	if len(decisions) != wantAttempts {
		t.Fatalf("logged %d decisions, want %d", len(decisions), wantAttempts)
	}
	for i, d := range decisions {
		if d.FailureClass != FailureTransport {
			t.Fatalf("decision %d: class = %q, want transport", i, d.FailureClass)
		}
		if d.RetryCount != i {
			t.Fatalf("decision %d: retry_count = %d, want %d", i, d.RetryCount, i)
		}
		wantAction := ActionRetry
		if i == len(decisions)-1 {
			wantAction = ActionGiveUp
		}
		if d.NextAction != wantAction {
			t.Fatalf("decision %d: next_action = %q, want %q", i, d.NextAction, wantAction)
		}
	}
	delays := sl.all()
	if len(delays) != DefaultRetryPolicy().MaxTransportRetries {
		t.Fatalf("recorded %d backoff delays, want %d", len(delays), DefaultRetryPolicy().MaxTransportRetries)
	}
	// Exponential backoff: 100ms, 200ms, 400ms.
	want := []time.Duration{100 * time.Millisecond, 200 * time.Millisecond, 400 * time.Millisecond}
	for i, d := range delays {
		if d != want[i] {
			t.Fatalf("delay %d = %v, want %v", i, d, want[i])
		}
	}
}

// TestCertificateVerificationFailure: the server presents a
// self-signed certificate the client does not trust. The failure must
// be classified TLS and must not be retried. This is the mode
// postfiatd cannot hit at the TLS layer (it sets verify_none), so it
// is also the documented divergence from postfiatd's behavior.
func TestCertificateVerificationFailure(t *testing.T) {
	ts := httptest.NewTLSServer(nil)
	defer ts.Close()
	host, port := splitHostPort(t, ts.URL[8:]) // strip "https://"

	// A verifying client: system roots do not trust the test server's
	// certificate.
	client := &TLSClient{TLSConfig: &tls.Config{ServerName: "example.com"}}
	conn, lg, _ := testConnector(client)
	_, err := conn.Connect(context.Background(), host, port)
	if err == nil {
		t.Fatal("expected a certificate verification failure")
	}
	var cerr *ClassifiedError
	if !errors.As(err, &cerr) {
		t.Fatalf("expected *ClassifiedError, got %T: %v", err, err)
	}
	if cerr.Class != FailureTLS {
		t.Fatalf("class = %q, want %q (err: %v)", cerr.Class, FailureTLS, err)
	}
	if cerr.Attempts != 1 {
		t.Fatalf("attempts = %d, want 1 (TLS failures are not retried)", cerr.Attempts)
	}
	// The underlying failure must be the x509 unknown-authority
	// error (value form, as the standard library returns it),
	// wrapped by the handshake's CertificateVerificationError.
	var unknownAuthority x509.UnknownAuthorityError
	if !errors.As(err, &unknownAuthority) {
		t.Fatalf("expected an x509.UnknownAuthorityError in the chain: %v", err)
	}
	if len(lg.all()) != 1 {
		t.Fatalf("logged %d decisions, want 1", len(lg.all()))
	}
}

// TestTimeout_PerAttempt: the server accepts but never completes the
// handshake, and each attempt has its own deadline (mirroring
// ConnectAttempt's 15 s timer). The failure must be classified
// timeout and retried once per policy, because the next attempt gets
// a fresh deadline.
func TestTimeout_PerAttempt(t *testing.T) {
	addr, closeFn := silentServer(t)
	defer closeFn()
	host, port := splitHostPort(t, addr)

	client := &TLSClient{TLSConfig: &tls.Config{ServerName: "localhost"}}
	rec := &deadlineRecorder{inner: client}
	conn, lg, _ := testConnector(rec)
	conn.AttemptTimeout = 100 * time.Millisecond
	_, err := conn.Connect(context.Background(), host, port)
	if err == nil {
		t.Fatal("expected a timeout failure")
	}
	var cerr *ClassifiedError
	if !errors.As(err, &cerr) {
		t.Fatalf("expected *ClassifiedError, got %T: %v", err, err)
	}
	if cerr.Class != FailureTimeout {
		t.Fatalf("class = %q, want %q (err: %v)", cerr.Class, FailureTimeout, err)
	}
	wantAttempts := DefaultRetryPolicy().MaxTimeoutRetries + 1
	if cerr.Attempts != wantAttempts {
		t.Fatalf("attempts = %d, want %d", cerr.Attempts, wantAttempts)
	}
	decisions := lg.all()
	if len(decisions) != wantAttempts {
		t.Fatalf("logged %d decisions, want %d", len(decisions), wantAttempts)
	}
	if decisions[0].NextAction != ActionRetry || decisions[1].NextAction != ActionGiveUp {
		t.Fatalf("decisions = %+v, want retry then give_up", decisions)
	}
	// The second attempt must start with a fresh deadline: the
	// per-attempt timeout is per attempt, not a single budget split
	// across retries.
	deadlines := rec.all()
	if len(deadlines) != wantAttempts {
		t.Fatalf("recorded %d attempt deadlines, want %d", len(deadlines), wantAttempts)
	}
	if !deadlines[1].After(deadlines[0]) {
		t.Fatalf("second attempt deadline %v is not after the first %v", deadlines[1], deadlines[0])
	}
	// Each attempt must also have started live, with most of its
	// 100 ms budget still remaining — a later deadline alone would
	// not prove the attempt could run.
	for i, r := range rec.allRemaining() {
		if r <= 50*time.Millisecond {
			t.Fatalf("attempt %d started with only %v remaining, want more than 50ms", i, r)
		}
	}
}

// TestTimeout_CallerDeadline: the caller's own deadline expires. The
// failure must be classified timeout, but no retry is attempted:
// retrying under an expired context cannot succeed.
func TestTimeout_CallerDeadline(t *testing.T) {
	addr, closeFn := silentServer(t)
	defer closeFn()
	host, port := splitHostPort(t, addr)

	client := &TLSClient{TLSConfig: &tls.Config{ServerName: "localhost"}}
	conn, lg, _ := testConnector(client)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_, err := conn.Connect(ctx, host, port)
	if err == nil {
		t.Fatal("expected a timeout failure")
	}
	var cerr *ClassifiedError
	if !errors.As(err, &cerr) {
		t.Fatalf("expected *ClassifiedError, got %T: %v", err, err)
	}
	if cerr.Class != FailureTimeout {
		t.Fatalf("class = %q, want %q (err: %v)", cerr.Class, FailureTimeout, err)
	}
	if cerr.Attempts != 1 {
		t.Fatalf("attempts = %d, want 1 (the caller's deadline has expired)", cerr.Attempts)
	}
	if len(lg.all()) != 1 || lg.all()[0].NextAction != ActionGiveUp {
		t.Fatalf("decisions = %+v, want a single give_up", lg.all())
	}
}

// TestSuccess: a verifying client against a server whose test
// certificate the client trusts. The connection must be established
// and the success decision logged.
func TestSuccess(t *testing.T) {
	ts := httptest.NewTLSServer(nil)
	defer ts.Close()
	host, port := splitHostPort(t, ts.URL[8:])

	pool := x509.NewCertPool()
	pool.AddCert(ts.Certificate())
	client := &TLSClient{TLSConfig: &tls.Config{
		RootCAs:    pool,
		ServerName: "example.com",
	}}
	conn, lg, _ := testConnector(client)
	c, err := conn.Connect(context.Background(), host, port)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer c.Close()
	decisions := lg.all()
	if len(decisions) != 1 {
		t.Fatalf("logged %d decisions, want 1", len(decisions))
	}
	d := decisions[0]
	if d.NextAction != ActionSucceed || d.FailureClass != "" || d.RetryCount != 0 {
		t.Fatalf("decision = %+v, want a success decision", d)
	}
}

// TestClassifyTable covers the error-type mapping directly.
func TestClassifyTable(t *testing.T) {
	cases := []struct {
		name  string
		err   error
		stage Stage
		want  FailureClass
	}{
		{"record header error value at handshake", tls.RecordHeaderError{Msg: "bad"}, StageHandshake, FailureTLS},
		{"record header error pointer at handshake", &tls.RecordHeaderError{Msg: "bad"}, StageHandshake, FailureTLS},
		{"record header error value at unknown stage", tls.RecordHeaderError{Msg: "bad"}, StageUnknown, FailureTLS},
		{"certificate verification error", &tls.CertificateVerificationError{Err: errors.New("unknown authority")}, StageHandshake, FailureTLS},
		{"unknown authority value", x509.UnknownAuthorityError{}, StageHandshake, FailureTLS},
		{"unknown authority pointer", &x509.UnknownAuthorityError{}, StageHandshake, FailureTLS},
		{"unknown authority value at unknown stage", x509.UnknownAuthorityError{}, StageUnknown, FailureTLS},
		{"certificate invalid value", x509.CertificateInvalidError{}, StageHandshake, FailureTLS},
		{"certificate invalid value at unknown stage", x509.CertificateInvalidError{}, StageUnknown, FailureTLS},
		{"hostname error value", x509.HostnameError{Certificate: nil, Host: "example.com"}, StageHandshake, FailureTLS},
		{"hostname error pointer", &x509.HostnameError{Certificate: nil, Host: "example.com"}, StageHandshake, FailureTLS},
		{"hostname error value at unknown stage", x509.HostnameError{Certificate: nil, Host: "example.com"}, StageUnknown, FailureTLS},
		{"tls alert string at handshake", errors.New("tls: received alert"), StageHandshake, FailureTLS},
		{"EOF at handshake", io.EOF, StageHandshake, FailureTLS},
		{"unexpected EOF at handshake", io.ErrUnexpectedEOF, StageHandshake, FailureTLS},
		{"connection refused", &net.OpError{Op: "dial", Err: errors.New("connection refused")}, StageDial, FailureTransport},
		{"DNS error", &net.DNSError{Err: "no such host", Name: "example.invalid"}, StageDial, FailureTransport},
		{"DNS timeout raw", &net.DNSError{Err: "server misbehaving", Name: "example.invalid", IsTimeout: true}, StageDial, FailureTimeout},
		{"DNS timeout raw at handshake", &net.DNSError{Err: "server misbehaving", Name: "example.invalid", IsTimeout: true}, StageHandshake, FailureTimeout},
		{"DNS timeout raw at unknown stage", &net.DNSError{Err: "server misbehaving", Name: "example.invalid", IsTimeout: true}, StageUnknown, FailureTimeout},
		{"EOF at dial", io.EOF, StageDial, FailureTransport},
		{"deadline exceeded", context.DeadlineExceeded, StageHandshake, FailureTimeout},
		{"deadline exceeded at dial", context.DeadlineExceeded, StageDial, FailureTimeout},
		{"verify-stage error", errors.New("peer key mismatch"), StageVerify, FailureApplication},
		{"OpError at verify is application", &net.OpError{Op: "read", Err: errors.New("connection reset by peer")}, StageVerify, FailureApplication},
		{"DNSError at verify is application", &net.DNSError{Err: "no such host", Name: "example.invalid"}, StageVerify, FailureApplication},
		{"deadline at verify is timeout", context.DeadlineExceeded, StageVerify, FailureTimeout},
		{"unknown error at dial", errors.New("something odd"), StageDial, FailureTransport},
		{"unknown error at handshake", errors.New("something odd"), StageHandshake, FailureTLS},
		{"unknown error at verify", errors.New("something odd"), StageVerify, FailureApplication},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Classify(tc.err, tc.stage); got != tc.want {
				t.Fatalf("Classify(%v, %s) = %q, want %q", tc.err, tc.stage, got, tc.want)
			}
		})
	}
}

// TestDecisionLogFields asserts the JSON decision event carries the
// five fields the task requires on a failure.
func TestDecisionLogFields(t *testing.T) {
	var buf bytes.Buffer
	client := &TLSClient{TLSConfig: &tls.Config{ServerName: "localhost"}}
	conn := &Connector{
		Client: client,
		Policy: DefaultRetryPolicy(),
		Logger: NewJSONLogger(&buf),
		Sleep:  func(context.Context, time.Duration) error { return nil },
	}
	port := closedPort(t)
	_, err := conn.Connect(context.Background(), "127.0.0.1", port)
	if err == nil {
		t.Fatal("expected a connection-refused failure")
	}
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != DefaultRetryPolicy().MaxTransportRetries+1 {
		t.Fatalf("logged %d JSON lines, want %d", len(lines), DefaultRetryPolicy().MaxTransportRetries+1)
	}
	for i, line := range lines {
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("line %d is not valid JSON: %v", i, err)
		}
		for _, field := range []string{"host", "port", "failure_class", "retry_count", "next_action"} {
			if _, ok := m[field]; !ok {
				t.Fatalf("line %d: missing required field %q in %s", i, field, line)
			}
		}
		if m["host"] != "127.0.0.1" {
			t.Fatalf("line %d: host = %v, want 127.0.0.1", i, m["host"])
		}
		if int(m["port"].(float64)) != port {
			t.Fatalf("line %d: port = %v, want %d", i, m["port"], port)
		}
		if m["failure_class"] != "transport" {
			t.Fatalf("line %d: failure_class = %v, want transport", i, m["failure_class"])
		}
		if int(m["retry_count"].(float64)) != i {
			t.Fatalf("line %d: retry_count = %v, want %d", i, m["retry_count"], i)
		}
		wantAction := "retry"
		if i == len(lines)-1 {
			wantAction = "give_up"
		}
		if m["next_action"] != wantAction {
			t.Fatalf("line %d: next_action = %v, want %s", i, m["next_action"], wantAction)
		}
	}
}

// TestVerifyHookApplicationFailure: the Verify hook rejects the peer
// after a successful handshake. The failure must be classified
// application and must not be retried.
func TestVerifyHookApplicationFailure(t *testing.T) {
	ts := httptest.NewTLSServer(nil)
	defer ts.Close()
	host, port := splitHostPort(t, ts.URL[8:])

	pool := x509.NewCertPool()
	pool.AddCert(ts.Certificate())
	client := &TLSClient{
		TLSConfig: &tls.Config{RootCAs: pool, ServerName: "example.com"},
		Verify: func(ctx context.Context, conn net.Conn) error {
			return errors.New("peer public key does not match the expected node key")
		},
	}
	conn, lg, _ := testConnector(client)
	_, err := conn.Connect(context.Background(), host, port)
	if err == nil {
		t.Fatal("expected an application verification failure")
	}
	var cerr *ClassifiedError
	if !errors.As(err, &cerr) {
		t.Fatalf("expected *ClassifiedError, got %T: %v", err, err)
	}
	if cerr.Class != FailureApplication {
		t.Fatalf("class = %q, want %q (err: %v)", cerr.Class, FailureApplication, err)
	}
	if cerr.Attempts != 1 {
		t.Fatalf("attempts = %d, want 1 (application failures are not retried)", cerr.Attempts)
	}
	if len(lg.all()) != 1 || lg.all()[0].FailureClass != FailureApplication {
		t.Fatalf("decision log = %+v, want one application failure", lg.all())
	}
}

// TestPolicyBackoff verifies the exponential backoff sequence and the
// cap.
func TestPolicyBackoff(t *testing.T) {
	p := DefaultRetryPolicy()
	p.MaxBackoff = 500 * time.Millisecond
	want := []time.Duration{100 * time.Millisecond, 200 * time.Millisecond, 400 * time.Millisecond, 500 * time.Millisecond, 500 * time.Millisecond}
	for i, w := range want {
		if got := p.backoff(FailureTransport, i); got != w {
			t.Fatalf("backoff(transport, %d) = %v, want %v", i, got, w)
		}
	}
	if got := p.backoff(FailureTLS, 0); got != 0 {
		t.Fatalf("backoff(tls, 0) = %v, want 0", got)
	}
	if got := p.backoff(FailureApplication, 0); got != 0 {
		t.Fatalf("backoff(application, 0) = %v, want 0", got)
	}
	// A negative configured base never delays a retry.
	p.TransportBackoff = -100 * time.Millisecond
	if got := p.backoff(FailureTransport, 0); got != 0 {
		t.Fatalf("backoff(transport, 0) with negative base = %v, want 0", got)
	}
	if got := p.backoff(FailureTransport, 3); got != 0 {
		t.Fatalf("backoff(transport, 3) with negative base = %v, want 0", got)
	}
}

// ipTLSServer returns a TLS server whose certificate is valid for
// 127.0.0.1 (IP SAN), plus a pool trusting its CA.
func ipTLSServer(t *testing.T) (*httptest.Server, *x509.CertPool) {
	t.Helper()
	caKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate CA key: %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create CA certificate: %v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("parse CA certificate: %v", err)
	}
	leafKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate leaf key: %v", err)
	}
	leafTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(2),
		Subject:               pkix.Name{CommonName: "127.0.0.1"},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create leaf certificate: %v", err)
	}
	ts := httptest.NewUnstartedServer(nil)
	ts.TLS = &tls.Config{Certificates: []tls.Certificate{{
		Certificate: [][]byte{leafDER},
		PrivateKey:  leafKey,
	}}}
	ts.StartTLS()
	pool := x509.NewCertPool()
	pool.AddCert(caCert)
	return ts, pool
}

// TestDefaultTLSClientDerivesServerName: a TLSClient with a verifying
// configuration that names no ServerName must still connect: the
// client derives the name from the destination host. The caller's
// configuration must not be mutated.
func TestDefaultTLSClientDerivesServerName(t *testing.T) {
	ts, pool := ipTLSServer(t)
	defer ts.Close()
	host, port := splitHostPort(t, ts.URL[8:])

	cfg := &tls.Config{RootCAs: pool} // no ServerName set
	client := &TLSClient{TLSConfig: cfg}
	conn, lg, _ := testConnector(client)
	c, err := conn.Connect(context.Background(), host, port)
	if err != nil {
		t.Fatalf("Connect without an explicit ServerName: %v", err)
	}
	defer c.Close()
	if cfg.ServerName != "" {
		t.Fatalf("caller's config was mutated: ServerName = %q", cfg.ServerName)
	}
	decisions := lg.all()
	if len(decisions) != 1 || decisions[0].NextAction != ActionSucceed {
		t.Fatalf("decisions = %+v, want one success decision", decisions)
	}
}

// TestCancellationDuringBackoff: the caller gives up while the
// connector waits out a backoff. The call must return near the
// caller's deadline (not after the full backoff), with a retry
// decision for the failed attempt and a termination event recording
// that the retry never ran.
func TestCancellationDuringBackoff(t *testing.T) {
	port := closedPort(t)
	policy := DefaultRetryPolicy()
	policy.TransportBackoff = 150 * time.Millisecond
	client := &TLSClient{TLSConfig: &tls.Config{ServerName: "localhost"}}
	lg := &sliceLogger{}
	conn := &Connector{Client: client, Policy: policy, Logger: lg}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := conn.Connect(ctx, "127.0.0.1", port)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected a failure")
	}
	var cerr *ClassifiedError
	if !errors.As(err, &cerr) {
		t.Fatalf("expected *ClassifiedError, got %T: %v", err, err)
	}
	if cerr.Class != FailureTimeout {
		t.Fatalf("class = %q, want timeout (the call ended on the caller's deadline)", cerr.Class)
	}
	if elapsed > 100*time.Millisecond {
		t.Fatalf("Connect took %v; cancellation during backoff was not honored", elapsed)
	}
	decisions := lg.all()
	if len(decisions) != 2 {
		t.Fatalf("logged %d decisions, want 2 (retry + termination)", len(decisions))
	}
	if decisions[0].FailureClass != FailureTransport || decisions[0].NextAction != ActionRetry {
		t.Fatalf("decision 0 = %+v, want transport/retry", decisions[0])
	}
	if decisions[1].FailureClass != FailureTimeout || decisions[1].NextAction != ActionGiveUp {
		t.Fatalf("decision 1 = %+v, want timeout/give_up (termination event)", decisions[1])
	}
}

// TestCancellationBeforeEntry: the caller's context is already done
// when Connect starts. The attempt must fail once as a timeout and
// must not be retried.
func TestCancellationBeforeEntry(t *testing.T) {
	port := closedPort(t)
	client := &TLSClient{TLSConfig: &tls.Config{ServerName: "localhost"}}
	conn, lg, _ := testConnector(client)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := conn.Connect(ctx, "127.0.0.1", port)
	if err == nil {
		t.Fatal("expected a failure")
	}
	var cerr *ClassifiedError
	if !errors.As(err, &cerr) {
		t.Fatalf("expected *ClassifiedError, got %T: %v", err, err)
	}
	if cerr.Class != FailureTimeout {
		t.Fatalf("class = %q, want timeout", cerr.Class)
	}
	if cerr.Attempts != 1 {
		t.Fatalf("attempts = %d, want 1", cerr.Attempts)
	}
	if len(lg.all()) != 1 || lg.all()[0].NextAction != ActionGiveUp {
		t.Fatalf("decisions = %+v, want a single give_up", lg.all())
	}
}

// sequenceClient returns a scripted sequence of failures, then
// success. It drives mixed-class retry tests.
type sequenceClient struct {
	mu    sync.Mutex
	steps []error // nil means success
	calls int
}

func (c *sequenceClient) Connect(ctx context.Context, network, address string) (net.Conn, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	i := c.calls
	c.calls++
	if i < len(c.steps) {
		if err := c.steps[i]; err != nil {
			return nil, err
		}
	}
	client, server := net.Pipe()
	server.Close()
	return client, nil
}

// TestMixedClassRetryBudgets: retry budgets are per class, not
// global. A transport failure, then a timeout, then a transport
// failure, then success: the timeout must still get its own retry
// after the transport retry, and the transport backoff exponent must
// count only transport retries (100ms, then 200ms), not the timeout
// in between.
func TestMixedClassRetryBudgets(t *testing.T) {
	refused := &StageError{Stage: StageDial, Err: &net.OpError{Op: "dial", Err: errors.New("connection refused")}}
	timeout := &StageError{Stage: StageHandshake, Err: context.DeadlineExceeded}
	sc := &sequenceClient{steps: []error{refused, timeout, refused, nil}}
	conn, lg, sl := testConnector(sc)
	c, err := conn.Connect(context.Background(), "127.0.0.1", 51235)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer c.Close()
	decisions := lg.all()
	if len(decisions) != 4 {
		t.Fatalf("logged %d decisions, want 4 (3 failures + success)", len(decisions))
	}
	want := []struct {
		class  FailureClass
		action Action
		count  int
	}{
		{FailureTransport, ActionRetry, 0},
		{FailureTimeout, ActionRetry, 1},
		{FailureTransport, ActionRetry, 2},
		{"", ActionSucceed, 3},
	}
	for i, w := range want {
		d := decisions[i]
		if d.FailureClass != w.class || d.NextAction != w.action || d.RetryCount != w.count {
			t.Fatalf("decision %d = %+v, want class=%q action=%q retry_count=%d", i, d, w.class, w.action, w.count)
		}
	}
	delays := sl.all()
	wantDelays := []time.Duration{100 * time.Millisecond, 100 * time.Millisecond, 200 * time.Millisecond}
	if len(delays) != len(wantDelays) {
		t.Fatalf("recorded %d delays, want %d", len(delays), len(wantDelays))
	}
	for i, d := range delays {
		if d != wantDelays[i] {
			t.Fatalf("delay %d = %v, want %v (transport backoff restarts per class)", i, d, wantDelays[i])
		}
	}
}

// TestVerifyHookNetworkErrorIsApplication: the Verify hook rejects
// the peer with a network-shaped error. The failure must still be
// classified application (the hook's verdict is final), not
// transport, and must not be retried.
func TestVerifyHookNetworkErrorIsApplication(t *testing.T) {
	ts := httptest.NewTLSServer(nil)
	defer ts.Close()
	host, port := splitHostPort(t, ts.URL[8:])

	pool := x509.NewCertPool()
	pool.AddCert(ts.Certificate())
	client := &TLSClient{
		TLSConfig: &tls.Config{RootCAs: pool, ServerName: "example.com"},
		Verify: func(ctx context.Context, conn net.Conn) error {
			return &net.OpError{Op: "read", Err: errors.New("connection reset by peer")}
		},
	}
	conn, lg, _ := testConnector(client)
	_, err := conn.Connect(context.Background(), host, port)
	if err == nil {
		t.Fatal("expected an application verification failure")
	}
	var cerr *ClassifiedError
	if !errors.As(err, &cerr) {
		t.Fatalf("expected *ClassifiedError, got %T: %v", err, err)
	}
	if cerr.Class != FailureApplication {
		t.Fatalf("class = %q, want %q (err: %v)", cerr.Class, FailureApplication, err)
	}
	if cerr.Attempts != 1 {
		t.Fatalf("attempts = %d, want 1 (application failures are not retried)", cerr.Attempts)
	}
	if len(lg.all()) != 1 || lg.all()[0].FailureClass != FailureApplication {
		t.Fatalf("decisions = %+v, want one application failure", lg.all())
	}
}

// deadlineRecorder records the deadline of each attempt context it
// sees, proving a retried attempt starts with a fresh deadline. It
// also records how much time remained on each context at entry, so a
// test can prove the attempt started live rather than already
// expired.
type deadlineRecorder struct {
	mu        sync.Mutex
	deadlines []time.Time
	remaining []time.Duration
	inner     Client
}

func (d *deadlineRecorder) Connect(ctx context.Context, network, address string) (net.Conn, error) {
	d.mu.Lock()
	if dl, ok := ctx.Deadline(); ok {
		d.deadlines = append(d.deadlines, dl)
		d.remaining = append(d.remaining, time.Until(dl))
	}
	d.mu.Unlock()
	return d.inner.Connect(ctx, network, address)
}

func (d *deadlineRecorder) all() []time.Time {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]time.Time, len(d.deadlines))
	copy(out, d.deadlines)
	return out
}

func (d *deadlineRecorder) allRemaining() []time.Duration {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]time.Duration, len(d.remaining))
	copy(out, d.remaining)
	return out
}

// TestVerifyHookRespectsAttemptTimeout: the Verify hook blocks until
// its context is done. The attempt deadline must bound the hook: the
// call ends as a timeout after the policy's one retry, not by hanging.
func TestVerifyHookRespectsAttemptTimeout(t *testing.T) {
	ts := httptest.NewTLSServer(nil)
	defer ts.Close()
	host, port := splitHostPort(t, ts.URL[8:])

	pool := x509.NewCertPool()
	pool.AddCert(ts.Certificate())
	client := &TLSClient{
		TLSConfig: &tls.Config{RootCAs: pool, ServerName: "example.com"},
		Verify: func(ctx context.Context, conn net.Conn) error {
			<-ctx.Done()
			return ctx.Err()
		},
	}
	conn, lg, _ := testConnector(client)
	conn.AttemptTimeout = 100 * time.Millisecond
	start := time.Now()
	_, err := conn.Connect(context.Background(), host, port)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected a timeout failure")
	}
	var cerr *ClassifiedError
	if !errors.As(err, &cerr) {
		t.Fatalf("expected *ClassifiedError, got %T: %v", err, err)
	}
	if cerr.Class != FailureTimeout {
		t.Fatalf("class = %q, want %q (err: %v)", cerr.Class, FailureTimeout, err)
	}
	if cerr.Attempts != 2 {
		t.Fatalf("attempts = %d, want 2 (one timeout retry)", cerr.Attempts)
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("Connect took %v; the Verify hook was not bounded by the attempt timeout", elapsed)
	}
	if len(lg.all()) != 2 {
		t.Fatalf("logged %d decisions, want 2", len(lg.all()))
	}
}
