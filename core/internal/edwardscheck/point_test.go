package edwardscheck

import (
	"testing"

	"filippo.io/edwards25519"
)

func TestSubgroupConstraints(t *testing.T) {
	base := edwards25519.NewGeneratorPoint()
	torsion, err := new(edwards25519.Point).SetBytes(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	mixed := new(edwards25519.Point).Add(base, torsion)
	for _, tc := range []struct {
		name            string
		encoded         []byte
		nonSmall, prime bool
	}{
		{"generator", base.Bytes(), true, true},
		{"mixed", mixed.Bytes(), true, false},
		{"torsion", torsion.Bytes(), false, false},
		{"truncated", base.Bytes()[1:], false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, ok := DecodeNonSmallOrder(tc.encoded); ok != tc.nonSmall {
				t.Errorf("non-small order = %t, want %t", ok, tc.nonSmall)
			}
			if _, ok := DecodePrimeOrder(tc.encoded); ok != tc.prime {
				t.Errorf("prime order = %t, want %t", ok, tc.prime)
			}
		})
	}
}
