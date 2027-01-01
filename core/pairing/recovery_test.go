package pairing

import (
	"bytes"
	"errors"
	"math"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/windshare/windshare/core/pairing/internal/spake2"
)

func TestDeliveryRecovery(t *testing.T) {
	offer := testSender(t, "https://example.org/team/pair", "042193605")
	want := deliveryLink(t)
	exchange := func(t *testing.T) (PendingReceipt, deliveryRecovery, []byte) {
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
		receiver, err := beginRecovery(pending, proof)
		clear(proof)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(receiver.destroy)
		return sender, receiver, original
	}

	t.Run("lost frame and lost retries", func(t *testing.T) {
		sender, receiver, original := exchange(t)
		assertDeliveryPrivate(t, receiver)
		keys := receiver.state.keys
		lost := receiver.request()
		request := receiver.request()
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
		replay = sender.Recover(receiver.request())
		if !bytes.Equal(replay, original) {
			t.Fatal("retry changed the original WSP4")
		}
		late := receiver.request()
		opened, err := receiver.open(replay)
		clear(replay)
		if err != nil {
			t.Fatal(err)
		}
		defer opened.destroy()
		assertCleared(t, keys.encryption, keys.recovery)
		assertRecoveryClosed(t, receiver, original)
		if opened.receipt() != nil {
			t.Fatal("recovery bypassed capability handoff")
		}
		assertSameCapability(t, want, acceptDelivery(t, opened))
		assertCleared(t, keys.receipt)
		if !sender.Confirm(opened.replayReceipt(original)) {
			t.Fatal("recovered delivery did not acknowledge the original WSP4")
		}
		assertSenderClosed(t, sender, late)
	})

	t.Run("reject invalid requests without advancing", func(t *testing.T) {
		sender, receiver, original := exchange(t)
		other, stranger, _ := exchange(t)
		proof := sender.RecoveryProof()
		request := receiver.request()
		wrongNumber, wrongTag := bytes.Clone(request), bytes.Clone(request)
		wrongNumber[0] ^= 1
		wrongTag[len(wrongTag)-1] ^= 1
		keys := sender.state.keys
		for _, invalid := range [][]byte{
			nil, proof, request[1:], append(bytes.Clone(request), 0), wrongNumber, wrongTag,
			stranger.request(), recoveryRequest(keys.recovery, other.RecoveryProof(), 1),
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
			for _, proof := range [][]byte{bad, sender.RecoveryProof()} {
				got, err := beginRecovery(pending, proof)
				if !errors.Is(err, spake2.ErrConfirmation) || got != (deliveryRecovery{}) {
					t.Fatal("failed sender proof left a usable session")
				}
			}
		}
	})

	t.Run("invalid retransmission consumes the keys", func(t *testing.T) {
		_, _, foreign := exchange(t)
		for _, change := range []func([]byte) []byte{
			func(b []byte) []byte { return b[:senderProofBytes] },
			func([]byte) []byte { return make([]byte, maxDeliveryBytes+1) },
			func(b []byte) []byte { b[0] ^= 1; return b },
			func(b []byte) []byte { b[len(b)-1] ^= 1; return b },
			func(b []byte) []byte { copy(b[senderProofBytes:], foreign[senderProofBytes:]); return b },
		} {
			_, receiver, original := exchange(t)
			keys := receiver.state.keys
			opened, err := receiver.open(change(bytes.Clone(original)))
			if !errors.Is(err, errDelivery) || opened != (openedDelivery{}) {
				t.Fatal("accepted an invalid retransmission")
			}
			assertCleared(t, keys.encryption, keys.receipt, keys.recovery)
			assertRecoveryClosed(t, receiver, original)
		}
	})

	t.Run("no counter wrap", func(t *testing.T) {
		sender, receiver, original := exchange(t)
		receiver.state.issued = math.MaxUint32 - 1
		if !bytes.Equal(sender.Recover(receiver.request()), original) || receiver.request() != nil {
			t.Fatal("request counter wrapped or stopped early")
		}
	})

	t.Run("cancellation", func(t *testing.T) {
		sender, receiver, original := exchange(t)
		request := receiver.request()
		proof, keys := receiver.state.proof, receiver.state.keys
		receiver.destroy()
		sender.Destroy()
		assertCleared(t, proof, keys.encryption, keys.receipt, keys.recovery)
		assertRecoveryClosed(t, receiver, original)
		assertRecoveryClosed(t, deliveryRecovery{}, original)
		assertSenderClosed(t, sender, request)
		assertSenderClosed(t, PendingReceipt{}, request)
	})

	t.Run("a delayed original and its replay open only once", func(t *testing.T) {
		sender, receiver, original := exchange(t)
		replay := sender.Recover(receiver.request())
		var wg sync.WaitGroup
		var opened atomic.Int32
		for _, wire := range [][]byte{original, replay} {
			wg.Go(func() {
				delivery, err := receiver.open(wire)
				if err == nil {
					opened.Add(1)
					delivery.destroy()
				} else if !errors.Is(err, errDelivery) {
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
		request := receiver.request()
		late := receiver.request()
		unseen := receiver.request()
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
		opened, err := receiver.open(original)
		if err != nil {
			t.Fatal(err)
		}
		defer opened.destroy()
		acceptDelivery(t, opened)
		receipt := opened.receipt()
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

func assertRecoveryClosed(t *testing.T, receiver deliveryRecovery, wire []byte) {
	t.Helper()
	if receiver.request() != nil {
		t.Fatal("closed receiver issued a request")
	}
	if _, err := receiver.open(wire); !errors.Is(err, errDelivery) {
		t.Fatal("closed receiver was usable")
	}
	receiver.destroy()
}

func assertSenderClosed(t *testing.T, sender PendingReceipt, request []byte) {
	t.Helper()
	if sender.RecoveryProof() != nil || sender.Recover(request) != nil {
		t.Fatal("closed sender released delivery material")
	}
	sender.Destroy()
}
