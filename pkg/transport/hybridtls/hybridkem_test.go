package hybridtls

import (
	"encoding/json"
	"errors"
	"testing"
)

// logResult records the handshake outcome in the test log in
// unedited form: the decapsulation outcome, the key-confirmation
// outcome, and the structured decision event.
func logResult(t *testing.T, result *HybridHandshakeResult, err error) {
	t.Helper()
	t.Logf("decapsulation error: %v", result.DecapsulationError)
	t.Logf("key confirmation ok: %v", result.ConfirmationOK)
	if err != nil {
		t.Logf("handshake error: %v", err)
	}
	decisionJSON, jsonErr := json.Marshal(result.Decision)
	if jsonErr != nil {
		t.Fatalf("marshal decision: %v", jsonErr)
	}
	t.Logf("decision: %s", decisionJSON)
}

// TestHybridKEMUntampered is the control: an untampered
// X25519MLKEM768 handshake succeeds, the key-confirmation tags
// match, and the run logs a success decision.
func TestHybridKEMUntampered(t *testing.T) {
	lg := &sliceLogger{}
	result, err := RunHybridHandshake(lg, TamperNone)
	if err != nil {
		t.Fatalf("untampered handshake: %v", err)
	}
	if result.DecapsulationError != nil {
		t.Fatalf("decapsulation error = %v, want nil", result.DecapsulationError)
	}
	if !result.ConfirmationOK {
		t.Fatal("key confirmation failed for an untampered handshake")
	}
	if result.Decision.NextAction != ActionSucceed {
		t.Fatalf("decision = %+v, want a success decision", result.Decision)
	}
	logResult(t, result, err)
}

// TestHybridKEMTamperedCiphertext is the tampered-ciphertext case:
// one bit of the ML-KEM ciphertext is flipped in flight. ML-KEM
// decapsulation must NOT error (implicit rejection returns a
// pseudorandom shared secret), and the tampering must be detected at
// key confirmation — not as a decapsulation or parse error.
func TestHybridKEMTamperedCiphertext(t *testing.T) {
	lg := &sliceLogger{}
	result, err := RunHybridHandshake(lg, TamperMLKEMCiphertext)
	if err == nil {
		t.Fatal("expected a key-confirmation failure for a tampered ciphertext")
	}
	var kce *KeyConfirmationError
	if !errors.As(err, &kce) {
		t.Fatalf("error = %T %v, want *KeyConfirmationError", err, err)
	}
	// Implicit rejection: decapsulation of a tampered same-length
	// ciphertext returns no error. If this were non-nil, the
	// tampering would have been detected at decapsulation, not at
	// key confirmation.
	if result.DecapsulationError != nil {
		t.Fatalf("decapsulation error = %v, want nil (implicit rejection: tampering is detected at key confirmation, not at decapsulation)", result.DecapsulationError)
	}
	if result.ConfirmationOK {
		t.Fatal("key confirmation passed for a tampered ciphertext")
	}
	if result.Decision.FailureClass != FailureTLS || result.Decision.NextAction != ActionGiveUp {
		t.Fatalf("decision = %+v, want tls/give_up", result.Decision)
	}
	decisions := lg.all()
	if len(decisions) != 1 {
		t.Fatalf("logged %d decisions, want 1", len(decisions))
	}
	// The logged event itself must carry the failure, not just the
	// returned result: assert the captured decision's fields.
	logged := decisions[0]
	if logged.FailureClass != FailureTLS || logged.NextAction != ActionGiveUp || logged.Stage != StageHandshake {
		t.Fatalf("logged decision = %+v, want handshake/tls/give_up", logged)
	}
	if logged.Error != err.Error() {
		t.Fatalf("logged decision error = %q, want %q", logged.Error, err.Error())
	}
	logResult(t, result, err)
}

// TestHybridKEMTamperedX25519 flips one bit in the client's X25519
// public key. The ML-KEM half is untouched, but the X25519 shared
// secrets diverge, so key confirmation must fail — again with no
// decapsulation error.
func TestHybridKEMTamperedX25519(t *testing.T) {
	lg := &sliceLogger{}
	result, err := RunHybridHandshake(lg, TamperX25519PublicKey)
	if err == nil {
		t.Fatal("expected a key-confirmation failure for a tampered X25519 public key")
	}
	if !IsKeyConfirmationError(err) {
		t.Fatalf("error = %T %v, want a key-confirmation error", err, err)
	}
	if result.DecapsulationError != nil {
		t.Fatalf("decapsulation error = %v, want nil", result.DecapsulationError)
	}
	if result.ConfirmationOK {
		t.Fatal("key confirmation passed for a tampered X25519 public key")
	}
	logResult(t, result, err)
}

// TestHybridKEMTamperedConfirmationTag flips one bit in the
// key-confirmation tag itself. The secrets agree, but the tag does
// not, so key confirmation must fail.
func TestHybridKEMTamperedConfirmationTag(t *testing.T) {
	lg := &sliceLogger{}
	result, err := RunHybridHandshake(lg, TamperConfirmationTag)
	if err == nil {
		t.Fatal("expected a key-confirmation failure for a tampered tag")
	}
	if !IsKeyConfirmationError(err) {
		t.Fatalf("error = %T %v, want a key-confirmation error", err, err)
	}
	if result.DecapsulationError != nil {
		t.Fatalf("decapsulation error = %v, want nil", result.DecapsulationError)
	}
	if result.ConfirmationOK {
		t.Fatal("key confirmation passed for a tampered tag")
	}
	logResult(t, result, err)
}

// TestHybridKEMTruncatedCiphertext is the contrast case: a
// malformed (shortened) ciphertext fails AT decapsulation with a
// parse error — "mlkem: invalid ciphertext length" — and is never a
// key-confirmation failure.
func TestHybridKEMTruncatedCiphertext(t *testing.T) {
	lg := &sliceLogger{}
	result, err := RunHybridHandshake(lg, TruncateCiphertext)
	if err == nil {
		t.Fatal("expected a decapsulation failure for a truncated ciphertext")
	}
	if IsKeyConfirmationError(err) {
		t.Fatalf("error = %v, want a decapsulation error, not a key-confirmation error", err)
	}
	if result.DecapsulationError == nil {
		t.Fatal("decapsulation error = nil, want a parse error for a truncated ciphertext")
	}
	if result.ConfirmationOK {
		t.Fatal("key confirmation passed for a truncated ciphertext")
	}
	if result.Decision.FailureClass != FailureTLS || result.Decision.NextAction != ActionGiveUp {
		t.Fatalf("decision = %+v, want tls/give_up", result.Decision)
	}
	logResult(t, result, err)
}
