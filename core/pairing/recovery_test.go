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
	password := testPassword(t, "https://example.org/team/pair", "042193605")
	want := deliveryLink(t)
	exchange := func(t *testing.T) (sealedDelivery, deliveryRecovery, []byte) {
		t.Helper()
		source := want.Clone()
		pending, sender := deliver(t, password, password, source)
		discardCapability(source)
		wire := sender.releaseInitial()
		if !validDeliverySize(wire) || sender.releaseInitial() != nil {
			t.Fatal("initial release must succeed exactly once")
		}
		original := bytes.Clone(wire)
		clear(wire)
		proof := sender.recoveryProof()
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
		replay := sender.recoverPayload(request)
		if !bytes.Equal(replay, original) {
			t.Fatal("a gap in request numbers prevented recovery")
		}
		clear(replay)
		if sender.recoverPayload(request) != nil || sender.recoverPayload(lost) != nil {
			t.Fatal("duplicate or stale request caused another write")
		}
		if !bytes.Equal(sender.recoveryProof(), original[:senderProofBytes]) {
			t.Fatal("disposal corrupted the proof")
		}
		replay = sender.recoverPayload(receiver.request())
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
		if !sender.confirmReceipt(opened.replayReceipt(original)) {
			t.Fatal("recovered delivery did not acknowledge the original WSP4")
		}
		assertSenderClosed(t, sender, late)
	})

	t.Run("unreleased delivery", func(t *testing.T) {
		_, sender := deliver(t, password, password, want)
		c := sender.state
		request := recoveryRequest(c.keys.recovery, c.payload[:senderProofBytes], 1)
		if sender.recoveryProof() != nil || sender.recoverPayload(request) != nil ||
			sender.confirmReceipt(receiptMAC(c.keys.receipt, c.payload)) {
			t.Fatal("prepared delivery was accessible before release")
		}
		var releases atomic.Int32
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				if sender.releaseInitial() != nil {
					releases.Add(1)
				}
			})
		}
		wg.Wait()
		if releases.Load() != 1 {
			t.Fatal("concurrent initial releases did not have a single winner")
		}
	})

	t.Run("reject invalid requests without advancing", func(t *testing.T) {
		sender, receiver, original := exchange(t)
		other, stranger, _ := exchange(t)
		proof := sender.recoveryProof()
		request := receiver.request()
		wrongNumber, wrongTag := bytes.Clone(request), bytes.Clone(request)
		wrongNumber[0] ^= 1
		wrongTag[len(wrongTag)-1] ^= 1
		keys := sender.state.keys
		for _, invalid := range [][]byte{
			nil, proof, request[1:], append(bytes.Clone(request), 0), wrongNumber, wrongTag,
			stranger.request(), recoveryRequest(keys.recovery, other.recoveryProof(), 1),
			recoveryRequest(keys.receipt, proof, 1), recoveryRequest(keys.recovery, proof, 0),
		} {
			if sender.recoverPayload(invalid) != nil {
				t.Fatal("unauthenticated recovery released ciphertext")
			}
		}
		if sender.confirmReceipt(request) || !bytes.Equal(sender.recoverPayload(request), original) {
			t.Fatal("invalid input consumed the delivery or advanced its counter")
		}
	})

	t.Run("failed confirmation consumes the attempt", func(t *testing.T) {
		other, _, _ := exchange(t)
		for _, bad := range [][]byte{nil, make([]byte, senderProofBytes+1), other.recoveryProof()} {
			pending, sender := deliver(t, password, password, want)
			sender.releaseInitial()
			for _, proof := range [][]byte{bad, sender.recoveryProof()} {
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
		if !bytes.Equal(sender.recoverPayload(receiver.request()), original) || receiver.request() != nil {
			t.Fatal("request counter wrapped or stopped early")
		}
	})

	t.Run("cancellation", func(t *testing.T) {
		sender, receiver, original := exchange(t)
		request := receiver.request()
		proof, keys := receiver.state.proof, receiver.state.keys
		receiver.destroy()
		sender.destroy()
		assertCleared(t, proof, keys.encryption, keys.receipt, keys.recovery)
		assertRecoveryClosed(t, receiver, original)
		assertRecoveryClosed(t, deliveryRecovery{}, original)
		assertSenderClosed(t, sender, request)
		assertSenderClosed(t, sealedDelivery{}, request)
	})

	t.Run("a delayed original and its replay open only once", func(t *testing.T) {
		sender, receiver, original := exchange(t)
		replay := sender.recoverPayload(receiver.request())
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
				if wire := sender.recoverPayload(request); wire != nil {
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
			if !sender.confirmReceipt(receipt) {
				t.Error("concurrent recovery prevented confirmation")
			}
		})
		inFlight := sender.recoverPayload(late)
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

func assertSenderClosed(t *testing.T, sender sealedDelivery, request []byte) {
	t.Helper()
	if sender.releaseInitial() != nil || sender.recoveryProof() != nil || sender.recoverPayload(request) != nil {
		t.Fatal("closed sender released delivery material")
	}
	sender.destroy()
}
