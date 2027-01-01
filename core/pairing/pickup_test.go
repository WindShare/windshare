package pairing_test

import (
	"bytes"
	"errors"
	"reflect"
	"testing"

	"github.com/windshare/windshare/core/link"
	"github.com/windshare/windshare/core/pairing"
)

func credentials(t *testing.T, service, digits string) (pairing.Context, pairing.Code) {
	t.Helper()
	code, err := pairing.ParseCode(digits)
	if err != nil {
		t.Fatal(err)
	}
	ctx, err := pairing.NewContext(service, code.Slot())
	if err != nil {
		t.Fatal(err)
	}
	return ctx, code
}

func TestPairingCredentials(t *testing.T) {
	const service = "https://example.org/team/pair"
	const digits = "042193605"
	ctx, code := credentials(t, service, digits)
	sender, err := pairing.NewSender(ctx, code)
	if err != nil {
		t.Fatal(err)
	}
	defer sender.Destroy()

	authenticate := func(t *testing.T, service, digits string) (pairing.DeliveryReceiver, pairing.AuthenticatedAttempt, error) {
		t.Helper()
		ctx, code := credentials(t, service, digits)
		pA, receiver, err := pairing.StartReceiver(ctx, code)
		if err != nil {
			t.Fatal(err)
		}
		defer receiver.Destroy()
		pB, attempt, err := sender.Answer(pA)
		clear(pA)
		if err != nil {
			t.Fatal(err)
		}
		defer attempt.Destroy()
		cA, delivery, err := receiver.Initiate(pB)
		clear(pB)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(delivery.Destroy)
		auth, err := attempt.Authenticate(cA)
		clear(cA)
		t.Cleanup(auth.Destroy)
		return delivery, auth, err
	}

	for _, tc := range []struct {
		name, service, digits string
	}{
		{"wrong secret", service, "042193606"},
		{"wrong slot", service, "043193605"},
		{"wrong service", "https://example.org/pair", digits},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, auth, err := authenticate(t, tc.service, tc.digits)
			if !errors.Is(err, pairing.ErrAuthentication) || auth != (pairing.AuthenticatedAttempt{}) {
				t.Fatal("mismatched credentials authorized a delivery")
			}
		})
	}

	// A failed pickup must leave the same sender available to fresh attempts.
	want, err := link.Parse("https://share.example/app/tVW-68OSeLBZTpU-#AgABAgMEBQYHCAkKCwwNDg8kQqCgOKPbpFQm33t9wk_E")
	if err != nil {
		t.Fatal(err)
	}
	want.Relays = append(want.Relays, "wss://relay.example/team")
	want.NodeAliases = []string{"jp1", "sg1"}
	for _, tc := range []struct {
		name string
		lost bool
	}{
		{"five frames", false},
		{"lost WSP4", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			delivery, auth, err := authenticate(t, "wss://EXAMPLE.org:443/team/pair/", digits)
			if err != nil {
				t.Fatal(err)
			}
			prepared, err := auth.Prepare(want)
			if err != nil {
				t.Fatal(err)
			}
			defer prepared.Destroy()
			wire, pending, err := prepared.Commit()
			if err != nil {
				t.Fatal(err)
			}
			defer pending.Destroy()
			open := delivery.Open
			if tc.lost {
				clear(wire)
				recovery, err := delivery.BeginRecovery(pending.RecoveryProof())
				if err != nil {
					t.Fatal(err)
				}
				defer recovery.Destroy()
				delivery.Destroy()
				wire = pending.Recover(recovery.Request())
				open = recovery.Open
			}
			opened, err := open(wire)
			delivery.Destroy()
			if err != nil {
				t.Fatal(err)
			}
			acceptPickup(t, opened, wire, pending, want)
		})
	}
}

func acceptPickup(t *testing.T, opened pairing.OpenedDelivery, wire []byte, pending pairing.PendingReceipt, want link.Link) {
	t.Helper()
	defer opened.Destroy()
	var retained link.Link
	if !opened.Accept(func(capability link.Link) bool {
		if opened.Receipt() != nil || opened.ReplayReceipt(wire) != nil {
			t.Fatal("acknowledged before adoption")
		}
		retained = capability
		return true
	}) {
		t.Fatal("handoff failed")
	}
	receipt := opened.Receipt()
	if !bytes.Equal(receipt, opened.ReplayReceipt(wire)) || !pending.Confirm(receipt) || pending.Confirm(receipt) {
		t.Fatal("expected one confirmation for the accepted frame")
	}
	opened.Destroy()
	if !reflect.DeepEqual(retained, want) {
		t.Fatal("retained capability changed after protocol cleanup")
	}
}
