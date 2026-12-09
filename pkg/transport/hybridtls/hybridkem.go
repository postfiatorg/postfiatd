package hybridtls

// Hybrid KEM handshake model (X25519MLKEM768).
//
// This file models the key-exchange step of a hybrid TLS handshake:
// X25519 combined with ML-KEM-768, as used by X25519MLKEM768. It is a
// test model of the handshake's failure modes, not a TLS
// implementation: it shows where a hybrid handshake fails and how
// that failure is classified, using the real standard-library
// primitives (crypto/ecdh X25519, crypto/mlkem ML-KEM-768).
//
// Key exchange, both sides ephemeral (TLS 1.3 style):
//   - the server holds an ML-KEM-768 decapsulation key and an X25519
//     keypair; it sends the ML-KEM encapsulation key and its X25519
//     public key;
//   - the client generates an X25519 ephemeral keypair, encapsulates
//     to the server's ML-KEM key (ciphertext + ML-KEM shared secret),
//     and derives the X25519 shared secret;
//   - both sides derive a handshake secret from the two shared
//     secrets and the client sends a key-confirmation tag (HMAC over
//     the transcript) so the server can verify the client derived
//     the same secret. The model covers the client-to-server
//     confirmation only; a production handshake confirms both
//     directions.
//
// The key derivation here is a model simplification (SHA-256 over the
// concatenated shared secrets, HMAC for the tag), not the TLS 1.3
// HKDF schedule. What the model preserves exactly is the failure
// semantics that matter for classification: ML-KEM decapsulation
// with implicit rejection, and detection of a tampered ciphertext at
// key confirmation.
//
// Tampered-ciphertext semantics (the case this file exists for):
// ML-KEM decapsulation of a well-formed but tampered ciphertext does
// NOT fail — implicit rejection returns a pseudorandom shared secret
// with a nil error, so there is no decapsulation error and no parse
// error to catch. The mismatch only surfaces when the two sides
// compare key-confirmation tags: the server derived a different
// secret, so the tag does not match. The failure is therefore
// detected at key confirmation, at the handshake stage, and
// classified TLS (fail fast, no retry): the peer's flight is
// unacceptable for this configuration. A malformed ciphertext (wrong
// length) is the contrast: decapsulation itself errors, which is a
// decapsulation/parse failure, not a key-confirmation failure.

import (
	"crypto/ecdh"
	"crypto/hmac"
	"crypto/mlkem"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"time"
)

// TamperMode selects what, if anything, is tampered with in the
// client's handshake flight before the server processes it.
type TamperMode int

const (
	// TamperNone runs the handshake untampered; it must succeed.
	TamperNone TamperMode = iota
	// TamperMLKEMCiphertext flips one bit in the ML-KEM ciphertext.
	// Decapsulation still succeeds (implicit rejection) and the
	// failure is detected at key confirmation.
	TamperMLKEMCiphertext
	// TamperX25519PublicKey flips one bit in the client's X25519
	// public key. The X25519 shared secrets diverge and the failure
	// is detected at key confirmation.
	TamperX25519PublicKey
	// TamperConfirmationTag flips one bit in the client's
	// key-confirmation tag. The secrets agree but the tag does not.
	TamperConfirmationTag
	// TruncateCiphertext shortens the ML-KEM ciphertext. Unlike the
	// tampered case, decapsulation itself errors: a parse failure.
	TruncateCiphertext
)

// KeyConfirmationError reports that the key-confirmation tags did
// not match. It is returned only after decapsulation succeeded,
// which is what distinguishes it from a decapsulation or parse
// error. A tag mismatch does not by itself prove the two sides
// derived different secrets: a corrupted tag or a changed transcript
// produces the same mismatch with agreeing secrets.
type KeyConfirmationError struct {
	Detail string
}

func (e *KeyConfirmationError) Error() string {
	return "key confirmation failed: " + e.Detail
}

// HybridHandshakeResult is the outcome of one modeled hybrid
// handshake run.
type HybridHandshakeResult struct {
	// DecapsulationError is the error (if any) from ML-KEM
	// decapsulation of the client's ciphertext. It is nil for a
	// tampered same-length ciphertext: implicit rejection returns a
	// pseudorandom shared secret without an error. It is non-nil
	// only for a malformed ciphertext.
	DecapsulationError error
	// ConfirmationOK reports whether the key-confirmation tags
	// matched. False with a nil DecapsulationError is the signature
	// of a tampered flight detected at key confirmation.
	ConfirmationOK bool
	// Decision is the structured decision-log event for this run
	// (stage handshake). Host is "x25519mlkem768" and port is 0:
	// this is a model run with no network peer.
	Decision Decision
}

// serverShare is the server's half of the handshake: its ML-KEM
// decapsulation key and its X25519 keypair.
type serverShare struct {
	kemDK  *mlkem.DecapsulationKey768
	x25519 *ecdh.PrivateKey
}

// clientFlight is what the client sends: the ML-KEM ciphertext, its
// X25519 public key, and its key-confirmation tag.
type clientFlight struct {
	ciphertext []byte
	x25519Pub  []byte
	tag        []byte
}

// deriveSecret combines the X25519 and ML-KEM shared secrets into
// the handshake secret. Model simplification, not the TLS 1.3 HKDF
// schedule: SHA-256 over the concatenated shared secrets.
func deriveSecret(ssX25519, ssKEM []byte) []byte {
	h := sha256.New()
	h.Write(ssX25519)
	h.Write(ssKEM)
	return h.Sum(nil)
}

// confirmationTag computes the key-confirmation tag for a handshake
// secret over the transcript hash.
func confirmationTag(secret, transcriptHash []byte) []byte {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte("hybrid-tls key confirmation"))
	mac.Write(transcriptHash)
	return mac.Sum(nil)
}

// transcriptHash binds the flight to the confirmation tag: the
// server's ML-KEM encapsulation key, the server's X25519 public key,
// the client's X25519 public key, and the ML-KEM ciphertext.
func transcriptHash(serverEK, serverX25519Pub, clientX25519Pub, ciphertext []byte) []byte {
	h := sha256.New()
	h.Write(serverEK)
	h.Write(serverX25519Pub)
	h.Write(clientX25519Pub)
	h.Write(ciphertext)
	return h.Sum(nil)
}

// RunHybridHandshake runs one modeled X25519MLKEM768 handshake,
// tampering with the client's flight as selected, and logs one
// structured decision event for the run. The decision is stage
// handshake; a key-confirmation failure is class TLS with action
// give_up (fail fast), a decapsulation/parse failure is class TLS
// with action give_up, and a successful run logs a success decision.
func RunHybridHandshake(logger Logger, tamper TamperMode) (*HybridHandshakeResult, error) {
	now := time.Now()
	decision := Decision{
		Timestamp:  now,
		Host:       "x25519mlkem768",
		Port:       0,
		Stage:      StageHandshake,
		RetryCount: 0,
	}
	finish := func(result *HybridHandshakeResult, err error) (*HybridHandshakeResult, error) {
		if err != nil {
			result.Decision.FailureClass = FailureTLS
			result.Decision.NextAction = ActionGiveUp
			result.Decision.Error = err.Error()
		} else {
			result.Decision.NextAction = ActionSucceed
		}
		if logger != nil {
			logger.Log(result.Decision)
		}
		return result, err
	}

	// Server share: ML-KEM-768 keypair + X25519 keypair.
	kemDK, err := mlkem.GenerateKey768()
	if err != nil {
		return nil, fmt.Errorf("generate ML-KEM-768 key: %w", err)
	}
	xPriv, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate X25519 key: %w", err)
	}
	share := &serverShare{kemDK: kemDK, x25519: xPriv}

	// Client side: encapsulate to the server's ML-KEM key, derive
	// the X25519 shared secret, compute the confirmation tag.
	ek := kemDK.EncapsulationKey()
	ssKEM, ct := ek.Encapsulate()
	clientXPriv, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate client X25519 key: %w", err)
	}
	serverXPub, err := ecdh.X25519().NewPublicKey(share.x25519.PublicKey().Bytes())
	if err != nil {
		return nil, fmt.Errorf("parse server X25519 public key: %w", err)
	}
	ssX, err := clientXPriv.ECDH(serverXPub)
	if err != nil {
		return nil, fmt.Errorf("client X25519 agreement: %w", err)
	}
	secret := deriveSecret(ssX, ssKEM)
	flight := &clientFlight{
		ciphertext: ct,
		x25519Pub:  clientXPriv.PublicKey().Bytes(),
	}
	flight.tag = confirmationTag(secret, transcriptHash(ek.Bytes(), share.x25519.PublicKey().Bytes(), flight.x25519Pub, flight.ciphertext))

	// Tamper with the flight as selected, before the server sees it.
	switch tamper {
	case TamperMLKEMCiphertext:
		flight.ciphertext[0] ^= 0x01
	case TamperX25519PublicKey:
		flight.x25519Pub[0] ^= 0x01
	case TamperConfirmationTag:
		flight.tag[0] ^= 0x01
	case TruncateCiphertext:
		flight.ciphertext = flight.ciphertext[:10]
	}

	result := &HybridHandshakeResult{Decision: decision}
	return finish(result, serverComplete(share, flight, result))
}

// serverComplete runs the server side of the modeled handshake: it
// decapsulates the ML-KEM ciphertext, derives the X25519 shared
// secret, and verifies the key-confirmation tag. It records the
// decapsulation outcome on the result and returns a
// *KeyConfirmationError only when decapsulation succeeded but the
// tags differ.
func serverComplete(share *serverShare, flight *clientFlight, result *HybridHandshakeResult) error {
	// ML-KEM decapsulation. A tampered same-length ciphertext
	// returns a pseudorandom shared secret with a NIL error
	// (implicit rejection): this step cannot detect tampering.
	ssKEM, err := share.kemDK.Decapsulate(flight.ciphertext)
	result.DecapsulationError = err
	if err != nil {
		// Malformed ciphertext: a decapsulation/parse failure,
		// detected here — not a key-confirmation failure.
		return fmt.Errorf("ML-KEM decapsulation: %w", err)
	}

	clientXPub, err := ecdh.X25519().NewPublicKey(flight.x25519Pub)
	if err != nil {
		return fmt.Errorf("parse client X25519 public key: %w", err)
	}
	ssX, err := share.x25519.ECDH(clientXPub)
	if err != nil {
		return fmt.Errorf("server X25519 agreement: %w", err)
	}
	secret := deriveSecret(ssX, ssKEM)
	ek := share.kemDK.EncapsulationKey()
	want := confirmationTag(secret, transcriptHash(ek.Bytes(), share.x25519.PublicKey().Bytes(), flight.x25519Pub, flight.ciphertext))
	if !hmac.Equal(want, flight.tag) {
		return &KeyConfirmationError{Detail: "key-confirmation tag mismatch"}
	}
	result.ConfirmationOK = true
	return nil
}

// IsKeyConfirmationError reports whether err is (or wraps) a
// *KeyConfirmationError.
func IsKeyConfirmationError(err error) bool {
	var kce *KeyConfirmationError
	return errors.As(err, &kce)
}
