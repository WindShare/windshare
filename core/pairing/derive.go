package pairing

import (
	"crypto/sha256"
	"crypto/sha512"
	"fmt"
	"io"
	"slices"
	"sync"

	"filippo.io/edwards25519"
	"golang.org/x/crypto/scrypt"
)

// These are protocol constants, never negotiated with the pairing service.
const (
	scryptN = 1 << 15
	scryptR = 8
	scryptP = 1
)

// Keep the native scalar separate from the reusable public Context. The
// sender can derive it once per offer, before accepting remote attempts.
type passwordScalar struct{ state *scalarState }

// An offer can close while an attempt is taking a snapshot. All handles
// share the same erasure decision, and a snapshot can never be half erased.
type scalarState struct {
	mu    sync.Mutex
	value edwards25519.Scalar
}

func deriveW(ctx Context, code Code) (passwordScalar, error) {
	if ctx.Slot() == (Slot{}) || ctx.Slot() != code.Slot() || code.Secret() == (Secret{}) {
		return passwordScalar{}, ErrInvalidCode
	}
	password := []byte(code.Secret().Digits())
	defer clear(password)
	seed, err := scrypt.Key(password, ctx.WSalt(), scryptN, scryptR, scryptP, sha256.Size)
	if err != nil {
		return passwordScalar{}, fmt.Errorf("pairing: derive password seed: %w", err)
	}
	defer clear(seed)

	// RFC 9382 §3.2 uses a Hash-sized MHF output. Widen it before
	// little-endian reduction modulo the subgroup order, without clamping.
	wide := sha512.Sum512(seed)
	defer clear(wide[:])
	state := new(scalarState)
	scalar, err := state.value.SetUniformBytes(wide[:])
	if err != nil {
		return passwordScalar{}, fmt.Errorf("pairing: reduce password scalar: %w", err)
	}
	if scalar.Equal(edwards25519.NewScalar()) == 1 {
		return passwordScalar{}, ErrInvalidCode
	}
	return passwordScalar{state}, nil
}

// Only the transcript uses big endian (RFC 9382 §3.3). Its caller owns
// the copy and can erase it as soon as NewTranscript returns.
func (w passwordScalar) transcriptBytes() []byte {
	if w.state == nil {
		return nil
	}
	w.state.mu.Lock()
	defer w.state.mu.Unlock()
	if w.state.value.Equal(edwards25519.NewScalar()) == 1 {
		return nil
	}
	encoded := w.state.value.Bytes()
	slices.Reverse(encoded)
	return encoded
}

func (w passwordScalar) destroy() {
	if w.state != nil {
		w.state.mu.Lock()
		w.state.value = edwards25519.Scalar{}
		w.state.mu.Unlock()
	}
}

func (passwordScalar) Format(state fmt.State, _ rune) {
	_, _ = io.WriteString(state, "[pairing scalar]")
}
