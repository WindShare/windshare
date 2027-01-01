package spake2

import (
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"sync"

	"filippo.io/edwards25519"

	"github.com/windshare/windshare/core/internal/edwardscheck"
)

var ErrPeerPoint = errors.New("spake2: invalid peer point")

// RFC 9382 §6, compressed edwards25519. Defer decoding and subgroup checks
// until the first pickup so importing pairing adds no curve work to sharing.
var (
	pointM = maskPoint("d048032c6ea0b6d697ddc2e86bda85a33adac920f1bf18e1b0c6d166a5cecdaf")
	pointN = maskPoint("d3bfb518f44f3430f29d0c92af503865a1ed3281dc69b35dd868ba85f886c4ab")
)

func maskPoint(encoded string) func() *edwards25519.Point {
	return sync.OnceValue(func() *edwards25519.Point {
		raw, err := hex.DecodeString(encoded)
		if err != nil {
			panic(err)
		}
		p, err := decodePeerPoint(raw)
		if err != nil {
			panic("spake2: invalid RFC 9382 constant")
		}
		return p
	})
}

// Rejection sampling keeps the exponent uniform over nonzero scalars.
// The subgroup order has 253 bits. Mask only the three unused high bits,
// then let SetCanonicalBytes reject candidates at or above the order.
func sampleScalar(random io.Reader, out *edwards25519.Scalar) error {
	const highMask = 0x1f
	var candidate [scalarBytes]byte
	defer clear(candidate[:])
	for {
		if _, err := io.ReadFull(random, candidate[:]); err != nil {
			return fmt.Errorf("spake2: sample scalar: %w", err)
		}
		candidate[len(candidate)-1] &= highMask
		if _, err := out.SetCanonicalBytes(candidate[:]); err == nil && out.Equal(edwards25519.NewScalar()) == 0 {
			return nil
		}
	}
}

// Both roles send sums of prime-order points. Require a unique encoding
// before the peer's bytes can enter the transcript or any secret arithmetic.
func decodePeerPoint(encoded []byte) (*edwards25519.Point, error) {
	p, ok := edwardscheck.DecodePrimeOrder(encoded)
	if !ok {
		return nil, ErrPeerPoint
	}
	return p, nil
}
