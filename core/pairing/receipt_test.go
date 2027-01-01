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

func acceptDelivery(t *testing.T, opened OpenedDelivery) link.Link {
	t.Helper()
	var retained link.Link
	if !opened.Accept(func(capability link.Link) bool {
		retained = capability
		return true
	}) {
		t.Fatal("failed to retain authority")
	}
	return retained
}

func TestDeliveryReceipt(t *testing.T) {
	offer := testSender(t, "https://example.org/team/pair", "042193605")
	want := deliveryLink(t)
	exchange := func(t *testing.T) (PendingReceipt, OpenedDelivery, []byte) {
		t.Helper()
		pending, sender, wire := deliver(t, offer.password, offer, want)
		opened, err := pending.Open(wire)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(opened.Destroy)
		return sender, opened, wire
	}

	t.Run("rejection", func(t *testing.T) {
		_, opened, wire := exchange(t)
		key := opened.state.receiptKey
		var rejected link.Link
		if opened.Accept(func(capability link.Link) bool {
			rejected = capability
			if opened.Receipt() != nil || opened.ReplayReceipt(wire) != nil {
				t.Fatal("acknowledged before acceptance")
			}
			return false
		}) {
			t.Fatal("rejected delivery counted as accepted")
		}
		assertCleared(t, rejected.ReadSecret, rejected.PKHash, key)
		assertClosedHandoff(t, opened, wire)
	})

	t.Run("missing adopter", func(t *testing.T) {
		_, opened, wire := exchange(t)
		capability, key := opened.state.capability, opened.state.receiptKey
		if opened.Accept(nil) {
			t.Fatal("accepted without an adopter")
		}
		assertCleared(t, capability.ReadSecret, capability.PKHash, key)
		assertClosedHandoff(t, opened, wire)
	})

	t.Run("retransmission", func(t *testing.T) {
		sender, opened, wire := exchange(t)
		if opened.Receipt() != nil || opened.ReplayReceipt(wire) != nil {
			t.Fatal("decryption acknowledged delivery")
		}
		acceptDelivery(t, opened)
		first := opened.Receipt()
		if len(first) != sha256.Size {
			t.Fatal("missing WSP5")
		}
		if opened.Accept(func(link.Link) bool { t.Fatal("opened twice"); return true }) {
			t.Fatal("accepted twice")
		}
		clear(first)
		for _, offset := range []int{0, senderProofBytes, len(wire) - 1} {
			altered := bytes.Clone(wire)
			altered[offset] ^= 1
			if opened.ReplayReceipt(altered) != nil {
				t.Fatal("replied to a different WSP4")
			}
		}
		replay := opened.ReplayReceipt(wire)
		if !bytes.Equal(replay, opened.Receipt()) || !sender.Confirm(replay) {
			t.Fatal("exact replay did not produce the original receipt")
		}
		if sender.Confirm(replay) || sender.RecoveryProof() != nil {
			t.Fatal("confirmed twice or retained recovery")
		}
	})

	t.Run("invalid receipts preserve recovery", func(t *testing.T) {
		sender, opened, wire := exchange(t)
		_, other, _ := exchange(t)
		acceptDelivery(t, opened)
		acceptDelivery(t, other)
		receipt := opened.Receipt()
		bad := bytes.Clone(receipt)
		bad[0] ^= 1
		wrongFrame := bytes.Clone(wire)
		wrongFrame[len(wrongFrame)-1] ^= 1
		keys := sender.state.keys
		for _, invalid := range [][]byte{
			nil, receipt[1:], append(bytes.Clone(receipt), 0), bad, other.Receipt(),
			receiptMAC(keys.recovery, wire), receiptMAC(keys.receipt, wrongFrame),
		} {
			if sender.Confirm(invalid) || !bytes.Equal(sender.RecoveryProof(), wire[:senderProofBytes]) {
				t.Fatal("invalid receipt changed sender state")
			}
		}
		cached := sender.state.payload
		if !sender.Confirm(receipt) {
			t.Fatal("valid receipt rejected")
		}
		assertCleared(t, keys.receipt, keys.recovery, cached)
	})

	t.Run("close during handoff", func(t *testing.T) {
		_, opened, wire := exchange(t)
		before := opened.state.capability.Clone()
		started, resume := make(chan struct{}), make(chan struct{})
		alias := opened
		var retained link.Link
		var accepted bool
		var wg sync.WaitGroup
		wg.Go(func() {
			accepted = alias.Accept(func(capability link.Link) bool {
				close(started)
				<-resume
				retained = capability
				return true
			})
		})
		<-started
		opened.Destroy()
		close(resume)
		wg.Wait()
		if !accepted || !reflect.DeepEqual(retained, before) {
			t.Fatal("cancellation revoked application authority")
		}
		assertClosedHandoff(t, alias, wire)
	})

	t.Run("concurrent duplicates", func(t *testing.T) {
		sender, opened, _ := exchange(t)
		var admissions, confirmations atomic.Int32
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				opened.Accept(func(link.Link) bool {
					admissions.Add(1)
					return true
				})
			})
		}
		wg.Wait()
		for range 8 {
			wg.Go(func() {
				if sender.Confirm(opened.Receipt()) {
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
		sender, opened, wire := exchange(t)
		acceptDelivery(t, opened)
		tag, payload := opened.state.tag, opened.state.payload
		receipt := opened.Receipt()
		var wg sync.WaitGroup
		wg.Go(sender.Destroy)
		wg.Go(opened.Destroy)
		wg.Go(func() { sender.Confirm(receipt) })
		inFlight := opened.ReplayReceipt(wire)
		wg.Wait()
		if inFlight != nil && !bytes.Equal(inFlight, receipt) {
			t.Fatal("partially cleared receipt escaped")
		}
		assertCleared(t, tag, payload)
		assertClosedHandoff(t, opened, wire)
		assertClosedHandoff(t, OpenedDelivery{}, wire)
		if sender.Confirm(receipt) || (PendingReceipt{}).Confirm(receipt) {
			t.Fatal("closed sender confirmed")
		}
	})
}

func assertClosedHandoff(t *testing.T, opened OpenedDelivery, wire []byte) {
	t.Helper()
	if opened.Receipt() != nil || opened.ReplayReceipt(wire) != nil ||
		opened.Accept(func(link.Link) bool { t.Fatal("revived handoff"); return true }) {
		t.Fatal("closed handoff was usable")
	}
	opened.Destroy()
}
