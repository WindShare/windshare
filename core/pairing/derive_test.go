package pairing

import (
	"encoding/hex"
	"errors"
	"slices"
	"testing"

	"filippo.io/edwards25519"

	"github.com/windshare/windshare/core/internal/testvec"
	"github.com/windshare/windshare/core/pairing/internal/spake2"
)

func TestDeriveW(t *testing.T) {
	file, err := testvec.Load("../testvectors/pairing-derive.json")
	if err != nil {
		t.Fatal(err)
	}
	if file.Kind != "pairing-derive" || len(file.Cases) == 0 {
		t.Fatal("missing pairing derivation vectors")
	}
	for _, tc := range file.Cases {
		t.Run(tc.Name, func(t *testing.T) {
			var v struct{ Service, Code, WBigEndian string }
			if err := tc.Decode(&v); err != nil {
				t.Fatal(err)
			}
			code, err := ParseCode(v.Code)
			if err != nil {
				t.Fatal(err)
			}
			ctx, err := NewContext(v.Service, code.Slot())
			if err != nil {
				t.Fatal(err)
			}
			password, err := derivePassword(ctx, code)
			if err != nil {
				t.Fatal(err)
			}
			defer password.Destroy()

			// Use the independently derived scalar as the peer. This
			// exercises the binding without exposing w on the handle.
			encoded, err := hex.DecodeString(v.WBigEndian)
			if err != nil {
				t.Fatal(err)
			}
			slices.Reverse(encoded)
			w, err := edwards25519.NewScalar().SetCanonicalBytes(encoded)
			if err != nil {
				t.Fatal(err)
			}
			peer := spake2.NewPassword(w, spake2.Binding{
				IdentityA: ReceiverIdentity, IdentityB: SenderIdentity, AAD: ctx.confirmationAAD,
			})
			defer peer.Destroy()
			want := deliveryLink(t)
			receiver, _, wire := deliver(t, password, Sender{peer}, want)
			opened, err := receiver.Open(wire)
			if err != nil {
				t.Fatal(err)
			}
			defer opened.Destroy()
			assertSameCapability(t, want, acceptDelivery(t, opened))
		})
	}
}

func TestDeriveWRejectsUnboundCode(t *testing.T) {
	ctx := contextForCode(t, "https://example.org", "042000000")
	other, err := ParseCode("043000000")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		ctx  Context
		code Code
	}{
		{Context{}, Code{}},
		{Context{}, other},
		{ctx, Code{}},
		{ctx, Code{slot: ctx.Slot()}},
		{ctx, other},
	} {
		if s, err := NewSender(tc.ctx, tc.code); !errors.Is(err, ErrInvalidCode) || s != (Sender{}) {
			t.Fatal("accepted missing or mismatched credentials")
		}
		if wire, r, err := StartReceiver(tc.ctx, tc.code); !errors.Is(err, ErrInvalidCode) || wire != nil || r != (Receiver{}) {
			t.Fatal("started pickup with missing or mismatched credentials")
		}
	}
}
