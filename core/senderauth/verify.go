// Package senderauth defines the sender-signature acceptance policy shared by
// native and browser receivers, independently of their cryptographic backends.
package senderauth

import (
	"bytes"
	"crypto/ed25519"
	"errors"

	"github.com/windshare/windshare/core/internal/edwardscheck"
)

var ErrPublicKey = errors.New("senderauth: public key must be canonical, nonzero and prime-order")

// Verifier owns a checked key snapshot and is safe for concurrent verification.
type Verifier struct {
	publicKey ed25519.PublicKey
}

// NewVerifier rejects the exceptional key encodings on which Ed25519 backends
// disagree. Prime-order identities also make the portable cofactored equation
// equivalent to the native equation when the signature point is prime-order.
func NewVerifier(publicKey ed25519.PublicKey) (*Verifier, error) {
	if _, ok := edwardscheck.DecodePrimeOrder(publicKey); !ok {
		return nil, ErrPublicKey
	}
	return &Verifier{publicKey: bytes.Clone(publicKey)}, nil
}

// Valid distinguishes a checked sender key from nil or zero-value verifiers.
func (v *Verifier) Valid() bool {
	return v != nil && len(v.publicKey) == ed25519.PublicKeySize
}

// PublicKey returns a copy so identity binding cannot mutate shared verification state.
func (v *Verifier) PublicKey() ed25519.PublicKey {
	if !v.Valid() {
		return nil
	}
	return bytes.Clone(v.publicKey)
}

func (v *Verifier) Verify(message, signature []byte) bool {
	if !v.Valid() || len(signature) != ed25519.SignatureSize {
		return false
	}
	if _, ok := edwardscheck.DecodeNonSmallOrder(signature[:ed25519.PublicKeySize]); !ok {
		return false
	}
	// The standard library checks canonical S and the cofactorless equation.
	// With a prime-order A, a successful equation implies prime-order R.
	return ed25519.Verify(v.publicKey, message, signature)
}

// Verify is for standalone proofs with no retained sender identity. Receivers
// must retain a Verifier across objects and messages instead.
func Verify(publicKey ed25519.PublicKey, message, signature []byte) bool {
	verifier, err := NewVerifier(publicKey)
	return err == nil && verifier.Verify(message, signature)
}
