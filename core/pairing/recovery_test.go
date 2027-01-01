package pairing

import (
	"bytes"
	"errors"
	"math"
	"sync"
	"sync/atomic"
	"testing"
)

func TestDeliveryRecovery(t *testing.T) {
	offer := testSender(t, "https://example.org/team/pair", "042193605")
	want := deliveryLink(t)
	exchange := func(t *testing.T) (PendingReceipt, DeliveryRecovery, []byte) {
		t.Helper()
		source := want.Clone()
		pending, sender, wire := deliver(t, offer.password, offer, source)
		discardCapability(source)
		if !validDeliverySize(wire) {
			t.Fatal("invalid initial delivery size")
		}
		original := bytes.Clone(wire)
		clear(wire)
		proof := sender.RecoveryProof()
		if !bytes.Equal(proof, original[:senderProofBytes]) {
			t.Fatal("expected only the original sender proof")
		}
		receiver, err := pending.BeginRecovery(proof)
		clear(proof)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(receiver.Destroy)
		return sender, receiver, original
	}

	t.Run("lost frame and lost retries", func(t *testing.T) {
		sender, receiver, original := exchange(t)
		assertDeliveryPrivate(t, receiver)
		keys := receiver.state.keys
		lost := receiver.Request()
		request := receiver.Request()
		replay := sender.Recover(request)
		if !bytes.Equal(replay, original) {
			t.Fatal("a gap in request numbers prevented recovery")
		}
		clear(replay)
		if sender.Recover(request) != nil || sender.Recover(lost) != nil {
			t.Fatal("duplicate or stale request caused another write")
		}
		if !bytes.Equal(sender.RecoveryProof(), original[:senderProofBytes]) {
			t.Fatal("disposal corrupted the proof")
		}
		replay = sender.Recover(receiver.Request())
		if !bytes.Equal(replay, original) {
			t.Fatal("retry changed the original WSP4")
		}
		late := receiver.Request()
		opened, err := receiver.Open(replay)
		clear(replay)
		if err != nil {
			t.Fatal(err)
		}
		defer opened.Destroy()
		assertCleared(t, keys.encryption, keys.recovery)
		assertRecoveryClosed(t, receiver, original)
		if opened.Receipt() != nil {
			t.Fatal("recovery bypassed capability handoff")
		}
		assertSameCapability(t, want, acceptDelivery(t, opened))
		assertCleared(t, keys.receipt)
		if !sender.Confirm(opened.ReplayReceipt(original)) {
			t.Fatal("recovered delivery did not acknowledge the original WSP4")
		}
		assertSenderClosed(t, sender, late)
	})

	t.Run("reject invalid requests without advancing", func(t *testing.T) {
		sender, receiver, original := exchange(t)
		other, stranger, _ := exchange(t)
		proof := sender.RecoveryProof()
		request := receiver.Request()
		wrongNumber, wrongTag := bytes.Clone(request), bytes.Clone(request)
		wrongNumber[0] ^= 1
		wrongTag[len(wrongTag)-1] ^= 1
		keys := sender.state.keys
		for _, invalid := range [][]byte{
			nil, proof, request[1:], append(bytes.Clone(request), 0), wrongNumber, wrongTag,
			stranger.Request(), recoveryRequest(keys.recovery, other.RecoveryProof(), 1),
			recoveryRequest(keys.receipt, proof, 1), recoveryRequest(keys.recovery, proof, 0),
		} {
			if sender.Recover(invalid) != nil {
				t.Fatal("unauthenticated recovery released ciphertext")
			}
		}
		if sender.Confirm(request) || !bytes.Equal(sender.Recover(request), original) {
			t.Fatal("invalid input consumed the delivery or advanced its counter")
		}
	})

	t.Run("failed confirmation consumes the attempt", func(t *testing.T) {
		other, _, _ := exchange(t)
		for _, bad := range [][]byte{nil, make([]byte, senderProofBytes+1), other.RecoveryProof()} {
			pending, sender, _ := deliver(t, offer.password, offer, want)
			if got, err := pending.BeginRecovery(bad); !errors.Is(err, ErrAuthentication) || got != (DeliveryRecovery{}) {
				t.Fatal("invalid sender proof started recovery")
			}
			if got, err := pending.BeginRecovery(sender.RecoveryProof()); !errors.Is(err, ErrInactive) || got != (DeliveryRecovery{}) {
				t.Fatal("failed sender proof left a usable session")
			}
		}
	})

	t.Run("invalid retransmission consumes the keys", func(t *testing.T) {
		_, _, foreign := exchange(t)
		for _, change := range []func([]byte) []byte{
			func(b []byte) []byte { return b[:senderProofBytes] },
			func([]byte) []byte { return make([]byte, MaxDeliveryBytes+1) },
			func(b []byte) []byte { b[0] ^= 1; return b },
			func(b []byte) []byte { b[len(b)-1] ^= 1; return b },
			func(b []byte) []byte { copy(b[senderProofBytes:], foreign[senderProofBytes:]); return b },
		} {
			_, receiver, original := exchange(t)
			keys := receiver.state.keys
			opened, err := receiver.Open(change(bytes.Clone(original)))
			if !errors.Is(err, ErrInvalidDelivery) || opened != (OpenedDelivery{}) {
				t.Fatal("accepted an invalid retransmission")
			}
			assertCleared(t, keys.encryption, keys.receipt, keys.recovery)
			assertRecoveryClosed(t, receiver, original)
		}
	})

	t.Run("no counter wrap", func(t *testing.T) {
		sender, receiver, original := exchange(t)
		receiver.state.issued = math.MaxUint32 - 1
		if !bytes.Equal(sender.Recover(receiver.Request()), original) || receiver.Request() != nil {
			t.Fatal("request counter wrapped or stopped early")
		}
	})

	t.Run("cancellation", func(t *testing.T) {
		sender, receiver, original := exchange(t)
		request := receiver.Request()
		proof, keys := receiver.state.proof, receiver.state.keys
		receiver.Destroy()
		sender.Destroy()
		assertCleared(t, proof, keys.encryption, keys.receipt, keys.recovery)
		assertRecoveryClosed(t, receiver, original)
		assertRecoveryClosed(t, DeliveryRecovery{}, original)
		assertSenderClosed(t, sender, request)
		assertSenderClosed(t, PendingReceipt{}, request)
	})

	t.Run("a delayed original and its replay open only once", func(t *testing.T) {
		sender, receiver, original := exchange(t)
		replay := sender.Recover(receiver.Request())
		var wg sync.WaitGroup
		var opened atomic.Int32
		for _, wire := range [][]byte{original, replay} {
			wg.Go(func() {
				delivery, err := receiver.Open(wire)
				if err == nil {
					opened.Add(1)
					delivery.Destroy()
				} else if !errors.Is(err, ErrInactive) {
					t.Errorf("unexpected duplicate result: %v", err)
				}
			})
		}
		wg.Wait()
		if opened.Load() != 1 {
			t.Fatal("duplicate delivery did not have a single winner")
		}
		assertRecoveryClosed(t, receiver, original)
	})

	t.Run("concurrent recovery and receipt", func(t *testing.T) {
		sender, receiver, original := exchange(t)
		request := receiver.Request()
		late := receiver.Request()
		unseen := receiver.Request()
		var writes atomic.Int32
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				if wire := sender.Recover(request); wire != nil {
					if !bytes.Equal(wire, original) {
						t.Error("corrupted retransmission")
					}
					writes.Add(1)
				}
			})
		}
		wg.Wait()
		if writes.Load() != 1 {
			t.Fatal("duplicate request did not result in exactly one write")
		}
		opened, err := receiver.Open(original)
		if err != nil {
			t.Fatal(err)
		}
		defer opened.Destroy()
		acceptDelivery(t, opened)
		receipt := opened.Receipt()
		wg.Go(func() {
			if !sender.Confirm(receipt) {
				t.Error("concurrent recovery prevented confirmation")
			}
		})
		inFlight := sender.Recover(late)
		wg.Wait()
		if inFlight != nil && !bytes.Equal(inFlight, original) {
			t.Fatal("partially retired ciphertext escaped")
		}
		assertSenderClosed(t, sender, unseen)
	})
}

func assertRecoveryClosed(t *testing.T, receiver DeliveryRecovery, wire []byte) {
	t.Helper()
	if receiver.Request() != nil {
		t.Fatal("closed receiver issued a request")
	}
	if _, err := receiver.Open(wire); !errors.Is(err, ErrInactive) {
		t.Fatal("closed receiver was usable")
	}
	receiver.Destroy()
}

func assertSenderClosed(t *testing.T, sender PendingReceipt, request []byte) {
	t.Helper()
	if sender.RecoveryProof() != nil || sender.Recover(request) != nil {
		t.Fatal("closed sender released delivery material")
	}
	sender.Destroy()
}
