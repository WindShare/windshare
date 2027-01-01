// Package edwardscheck decodes public edwards25519 points under explicit
// subgroup constraints. Each protocol chooses the constraint for its field.
package edwardscheck

import (
	"crypto/subtle"

	"filippo.io/edwards25519"
)

// DecodeNonSmallOrder admits mixed-order points. This weaker check suffices
// only when another check (such as the signature equation) rules them out.
func DecodeNonSmallOrder(encoded []byte) (*edwards25519.Point, bool) {
	p, err := new(edwards25519.Point).SetBytes(encoded)
	// SetBytes also accepts unreduced y and the negative encoding of x = 0.
	if err != nil || subtle.ConstantTimeCompare(p.Bytes(), encoded) != 1 {
		return nil, false
	}
	if new(edwards25519.Point).MultByCofactor(p).Equal(edwards25519.NewIdentityPoint()) == 1 {
		return nil, false
	}
	return p, true
}

// DecodePrimeOrder requires a canonical, non-identity point of order L.
func DecodePrimeOrder(encoded []byte) (*edwards25519.Point, bool) {
	p, ok := DecodeNonSmallOrder(encoded)
	if !ok {
		return nil, false
	}
	// Scalars are reduced modulo L. Compute [L]P as [L-1]P + P so the
	// subgroup test doesn't silently turn into multiplication by zero.
	product := new(edwards25519.Point).ScalarMult(orderMinusOne, p)
	if product.Add(product, p).Equal(edwards25519.NewIdentityPoint()) != 1 {
		return nil, false
	}
	return p, true
}

var orderMinusOne = func() *edwards25519.Scalar {
	one := [32]byte{1}
	s, err := edwards25519.NewScalar().SetCanonicalBytes(one[:])
	if err != nil {
		panic(err)
	}
	return s.Negate(s)
}()
