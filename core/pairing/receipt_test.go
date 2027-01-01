package pairing

import (
	"bytes"
	"crypto/sha256"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/windshare/windshare/core/link"
)

func acceptDelivery(t *testing.T, opened openedDelivery) link.Link {
	t.Helper()
	var retained link.Link
	if !opened.accept(func(capability link.Link) bool {
		retained = capability
		return true
	}) {
		t.Fatal("failed to retain authority")
	}
	return retained
}

func TestDeliveryReceipt(t *testing.T) {
	password := testPassword(t, "https://example.org/team/pair", "042193605")
	want := deliveryLink(t)
	exchange := func(t *testing.T) (sealedDelivery, openedDelivery) {
		t.Helper()
		pending, sender := deliver(t, password, password, want)
		wire := sender.payload()
		opened, err := openDelivery(pending, wire)
		clear(wire)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(opened.destroy)
		return sender, opened
	}

	t.Run("rejection", func(t *testing.T) {
		sender, opened := exchange(t)
		wire := sender.payload()
		key := opened.state.receiptKey
		var rejected link.Link
		if opened.accept(func(capability link.Link) bool {
			rejected = capability
			if opened.receipt() != nil || opened.replayReceipt(wire) != nil {
				t.Fatal("acknowledged before acceptance")
			}
			return false
		}) {
			t.Fatal("rejected delivery counted as accepted")
		}
		assertCleared(t, rejected.ReadSecret, rejected.PKHash, key)
		assertClosedHandoff(t, opened, wire)
	})

	t.Run("retransmission", func(t *testing.T) {
		sender, opened := exchange(t)
		wire := sender.payload()
		if opened.receipt() != nil || opened.replayReceipt(wire) != nil {
			t.Fatal("decryption acknowledged delivery")
		}
		acceptDelivery(t, opened)
		first := opened.receipt()
		if len(first) != sha256.Size {
			t.Fatal("missing WSP5")
		}
		if opened.accept(func(link.Link) bool { t.Fatal("opened twice"); return true }) {
			t.Fatal("accepted twice")
		}
		clear(first)
		for _, offset := range []int{0, senderProofBytes, len(wire) - 1} {
			altered := bytes.Clone(wire)
			altered[offset] ^= 1
			if opened.replayReceipt(altered) != nil {
				t.Fatal("replied to a different WSP4")
			}
		}
		replay := opened.replayReceipt(wire)
		if !bytes.Equal(replay, opened.receipt()) || !sender.confirmReceipt(replay) {
			t.Fatal("exact replay did not produce the original receipt")
		}
		if sender.confirmReceipt(replay) || sender.payload() != nil {
			t.Fatal("confirmed twice or retained recovery")
		}
	})

	t.Run("invalid receipts preserve recovery", func(t *testing.T) {
		sender, opened := exchange(t)
		_, other := exchange(t)
		acceptDelivery(t, opened)
		acceptDelivery(t, other)
		wire, receipt := sender.payload(), opened.receipt()
		bad := bytes.Clone(receipt)
		bad[0] ^= 1
		wrongFrame := bytes.Clone(wire)
		wrongFrame[len(wrongFrame)-1] ^= 1
		keys := sender.state.keys
		for _, invalid := range [][]byte{
			nil, receipt[1:], append(bytes.Clone(receipt), 0), bad, other.receipt(),
			deliveryMAC(keys.recovery, wire), deliveryMAC(keys.receipt, wrongFrame),
		} {
			if sender.confirmReceipt(invalid) || !bytes.Equal(sender.payload(), wire) {
				t.Fatal("invalid receipt changed sender state")
			}
		}
		cached := sender.state.payload
		if !sender.confirmReceipt(receipt) {
			t.Fatal("valid receipt rejected")
		}
		assertCleared(t, keys.receipt, keys.recovery, cached)
	})

	t.Run("close during handoff", func(t *testing.T) {
		sender, opened := exchange(t)
		before := opened.state.capability.Clone()
		started, resume := make(chan struct{}), make(chan struct{})
		alias := opened
		var retained link.Link
		var accepted bool
		var wg sync.WaitGroup
		wg.Go(func() {
			accepted = alias.accept(func(capability link.Link) bool {
				close(started)
				<-resume
				retained = capability
				return true
			})
		})
		<-started
		opened.destroy()
		close(resume)
		wg.Wait()
		if !accepted || !reflect.DeepEqual(retained, before) {
			t.Fatal("cancellation revoked application authority")
		}
		assertClosedHandoff(t, alias, sender.payload())
	})

	t.Run("concurrent duplicates", func(t *testing.T) {
		sender, opened := exchange(t)
		var admissions, confirmations atomic.Int32
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				opened.accept(func(link.Link) bool {
					admissions.Add(1)
					return true
				})
			})
		}
		wg.Wait()
		for range 8 {
			wg.Go(func() {
				if sender.confirmReceipt(opened.receipt()) {
					confirmations.Add(1)
				}
			})
		}
		wg.Wait()
		if admissions.Load() != 1 || confirmations.Load() != 1 {
			t.Fatal("duplicate admission or confirmation")
		}
	})

	t.Run("destruction", func(t *testing.T) {
		sender, opened := exchange(t)
		wire := sender.payload()
		acceptDelivery(t, opened)
		tag, payload := opened.state.tag, opened.state.payload
		receipt := opened.receipt()
		var wg sync.WaitGroup
		wg.Go(sender.destroy)
		wg.Go(opened.destroy)
		wg.Go(func() { sender.confirmReceipt(receipt) })
		inFlight := opened.replayReceipt(wire)
		wg.Wait()
		if inFlight != nil && !bytes.Equal(inFlight, receipt) {
			t.Fatal("partially cleared receipt escaped")
		}
		assertCleared(t, tag, payload)
		assertClosedHandoff(t, opened, wire)
		assertClosedHandoff(t, openedDelivery{}, wire)
		if sender.confirmReceipt(receipt) || (sealedDelivery{}).confirmReceipt(receipt) {
			t.Fatal("closed sender confirmed")
		}
	})
}

func assertClosedHandoff(t *testing.T, opened openedDelivery, wire []byte) {
	t.Helper()
	if opened.receipt() != nil || opened.replayReceipt(wire) != nil ||
		opened.accept(func(link.Link) bool { t.Fatal("revived handoff"); return true }) {
		t.Fatal("closed handoff was usable")
	}
	opened.destroy()
}
