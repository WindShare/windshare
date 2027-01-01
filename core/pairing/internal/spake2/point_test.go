package spake2

import (
	"encoding/hex"
	"errors"
	"testing"

	"github.com/windshare/windshare/core/internal/testvec"
)

func TestPeerPoint(t *testing.T) {
	file, err := testvec.Load("../../../testvectors/spake2-points.json")
	if err != nil {
		t.Fatal(err)
	}
	if file.Kind != "spake2-points" || len(file.Cases) == 0 {
		t.Fatal("missing SPAKE2 point vectors")
	}
	for _, tc := range file.Cases {
		t.Run(tc.Name, func(t *testing.T) {
			var v struct {
				PointHex string
				Accepted bool
			}
			if err := tc.Decode(&v); err != nil {
				t.Fatal(err)
			}
			frame := decode(t, v.PointHex)
			p, err := decodePeerPoint(frame)
			clear(frame)
			if !v.Accepted {
				if p != nil || !errors.Is(err, ErrPeerPoint) {
					t.Fatal("invalid point must fail without returning a point")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if hex.EncodeToString(p.Bytes()) != v.PointHex {
				t.Fatal("peer point changed after releasing the frame")
			}
		})
	}
}
