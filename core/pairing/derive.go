package pairing

import (
	"crypto/sha256"
	"crypto/sha512"
	"fmt"

	"filippo.io/edwards25519"
	"golang.org/x/crypto/scrypt"

	"github.com/windshare/windshare/core/pairing/internal/spake2"
)

// These are protocol constants, never negotiated with the pairing service.
const (
	scryptN = 1 << 15
	scryptR = 8
	scryptP = 1
)

// Bind both uses of the service and slot at derivation time. A later attempt
// must not be able to substitute another context for key confirmation.
func derivePassword(ctx Context, code Code) (spake2.Password, error) {
	if ctx.Slot() == (Slot{}) || ctx.Slot() != code.Slot() || code.Secret() == (Secret{}) {
		return spake2.Password{}, ErrInvalidCode
	}
	password := []byte(code.Secret().Digits())
	defer clear(password)
	seed, err := scrypt.Key(password, ctx.WSalt(), scryptN, scryptR, scryptP, sha256.Size)
	if err != nil {
		return spake2.Password{}, fmt.Errorf("pairing: derive password seed: %w", err)
	}
	defer clear(seed)

	// RFC 9382 §3.2 uses a Hash-sized MHF output. Widen it before
	// little-endian reduction modulo the subgroup order, without clamping.
	wide := sha512.Sum512(seed)
	defer clear(wide[:])
	scalar, err := edwards25519.NewScalar().SetUniformBytes(wide[:])
	if err != nil {
		return spake2.Password{}, fmt.Errorf("pairing: reduce password scalar: %w", err)
	}
	defer scalar.Set(edwards25519.NewScalar())
	if scalar.Equal(edwards25519.NewScalar()) == 1 {
		return spake2.Password{}, ErrInvalidCode
	}
	return spake2.NewPassword(scalar, spake2.Binding{
		IdentityA: ReceiverIdentity, IdentityB: SenderIdentity, AAD: ctx.confirmationAAD,
	}), nil
}
