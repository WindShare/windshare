package pairing

import (
	"bytes"
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/core/pairing"
	"github.com/windshare/windshare/core/pairing/wire"
	"github.com/windshare/windshare/engine/internal/share"
)

func TestLeaseLossAfterCommitRemainsUnconfirmed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newPipe()
		p.automatic(12)
		p.reject(renewOp, byte(wire.LeaseLost))
		pool, service := testPool(t, p)
		owner := publish(t)
		generation, err := pool.Open(t.Context(), owner, service, share.SinglePickup)
		if err != nil {
			t.Fatal(err)
		}
		code, err := owner.PairingCode(generation)
		if err != nil {
			t.Fatal(err)
		}
		binding, err := pairing.NewContext(pool.Directory.network.Service, code.Slot())
		if err != nil {
			t.Fatal(err)
		}
		point, receiver, err := pairing.StartReceiver(binding, code)
		if err != nil {
			t.Fatal(err)
		}
		defer receiver.Destroy()
		lease := p.recorded()[1][requestHeader:]
		id := wire.AttemptID{7}
		route := append(bytes.Clone(lease), id[:]...)
		send := func(kind byte, body []byte) {
			p.incoming <- append(append([]byte{1, kind}, route...), body...)
			synctest.Wait()
		}
		// The same slot with another token must never reach the offer.
		route[len(lease)-1] ^= 1
		send(incomingEvent, point)
		if len(p.recorded()) != 2 {
			t.Fatal("stale lease routed")
		}
		route[len(lease)-1] ^= 1
		send(incomingEvent, point)
		writes := p.recorded()
		if len(writes) != 3 || writes[2][1] != answerOp {
			t.Fatal("answer missing")
		}
		proof, delivery, err := receiver.Initiate(writes[2][frameHeader+len(route):])
		if err != nil {
			t.Fatal(err)
		}
		defer delivery.Destroy()
		send(proofEvent, proof)
		send(proofEvent, proof)
		send(receiptEvent, make([]byte, len(proof)))
		writes = p.recorded()
		if len(writes) != 4 || writes[3][1] != deliverOp || owner.PairingStatus().Phase != share.PairingConsumed {
			t.Fatal("replay or invalid receipt retired the delivery")
		}
		time.Sleep(9 * time.Second)
		synctest.Wait()
		status := owner.PairingStatus()
		if status.Phase != share.PairingUnconfirmed || status.Confirmed != 0 || status.LastDelivery != share.DeliveryUnconfirmed || !p.closed.Load() {
			t.Fatal("lost ownership changed the outcome of an uncertain delivery", status)
		}
	})
}
