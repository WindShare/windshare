package pairing

import (
	"errors"
	"sync"
	"testing"
)

func TestReceiverLifecycle(t *testing.T) {
	sender := testSender(t, "https://example.org/team/pair", "042193605")
	start := func(t *testing.T) (Receiver, []byte, SenderAttempt) {
		t.Helper()
		pA, receiver, err := startReceiver(sender.password)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(receiver.Destroy)
		pB, attempt, err := sender.Answer(pA)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(attempt.Destroy)
		return receiver, pB, attempt
	}

	t.Run("invalid response consumes the exchange", func(t *testing.T) {
		r, pB, _ := start(t)
		assertDeliveryPrivate(t, r)
		if cA, d, err := r.Initiate(nil); !errors.Is(err, ErrInvalidResponse) || cA != nil || d != (DeliveryReceiver{}) {
			t.Fatal("invalid WSP2 created a delivery receiver")
		}
		cancelled, _, _ := start(t)
		alias := cancelled
		alias.Destroy()
		for _, closed := range []Receiver{r, cancelled, {}} {
			if cA, d, err := closed.Initiate(pB); !errors.Is(err, ErrInactive) || cA != nil || d != (DeliveryReceiver{}) {
				t.Fatal("inactive receiver initiated a delivery")
			}
			closed.Destroy()
		}
	})

	t.Run("only one callback releases WSP3", func(t *testing.T) {
		r, pB, attempt := start(t)
		var cA []byte
		d := singleWinner(t, func() (DeliveryReceiver, error) {
			proof, delivery, err := r.Initiate(pB)
			if err == nil {
				cA = proof
			} else if proof != nil {
				t.Error("duplicate WSP2 released a proof")
			}
			return delivery, err
		})
		r.Destroy()
		defer d.Destroy()
		assertDeliveryPrivate(t, d)
		auth, err := attempt.Authenticate(cA)
		if err != nil {
			t.Fatal(err)
		}
		defer auth.Destroy()
	})

	want := deliveryLink(t)
	t.Run("cancel before sender confirmation", func(t *testing.T) {
		d, pending, wire := deliver(t, sender.password, sender, want)
		alias := d
		alias.Destroy()
		for _, closed := range []DeliveryReceiver{d, {}} {
			rejectDelivery(t, closed, nil, ErrInactive)
			rejectDelivery(t, closed, wire, ErrInactive)
			if got, err := closed.BeginRecovery(pending.RecoveryProof()); !errors.Is(err, ErrInactive) || got != (DeliveryRecovery{}) {
				t.Fatal("inactive attempt started recovery")
			}
			closed.Destroy()
		}
	})

	t.Run("original races recovery proof", func(t *testing.T) {
		d, pending, wire := deliver(t, sender.password, sender, want)
		proof := pending.RecoveryProof()
		var recovery DeliveryRecovery
		var recoveryErr error
		var wg sync.WaitGroup
		wg.Go(func() { recovery, recoveryErr = d.BeginRecovery(proof) })
		opened, err := d.Open(wire)
		wg.Wait()
		d.Destroy()
		if recoveryErr == nil {
			if !errors.Is(err, ErrInactive) || opened != (OpenedDelivery{}) {
				t.Fatal("recovery did not exclude original delivery")
			}
			// The original can still be used without a retransmission.
			opened, err = recovery.Open(wire)
		} else if !errors.Is(recoveryErr, ErrInactive) || recovery != (DeliveryRecovery{}) {
			t.Fatal("delivery did not exclude recovery")
		}
		recovery.Destroy()
		if err != nil {
			t.Fatal(err)
		}
		defer opened.Destroy()
		assertSameCapability(t, want, acceptDelivery(t, opened))
		if !pending.Confirm(opened.Receipt()) {
			t.Fatal("late cleanup prevented confirmation")
		}
	})
}
