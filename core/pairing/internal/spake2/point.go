package spake2

import (
	"errors"

	"filippo.io/edwards25519"

	"github.com/windshare/windshare/core/internal/edwardscheck"
)

var ErrPeerPoint = errors.New("spake2: invalid peer point")

// Both roles send sums of prime-order points. Require a unique encoding
// before the peer's bytes can enter the transcript or any secret arithmetic.
func decodePeerPoint(encoded []byte) (*edwards25519.Point, error) {
	p, ok := edwardscheck.DecodePrimeOrder(encoded)
	if !ok {
		return nil, ErrPeerPoint
	}
	return p, nil
}
