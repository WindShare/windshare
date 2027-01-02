package pairing

import (
	"bytes"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/core/link"
	"github.com/windshare/windshare/core/pairing"
	"github.com/windshare/windshare/core/pairing/wire"
	"github.com/windshare/windshare/engine/internal/share"
)

type pickupRoute struct {
	socket *pipe
	header []byte
}

func (p *pipe) route(lease []byte, id wire.AttemptID) pickupRoute {
	return pickupRoute{p, append(bytes.Clone(lease), id[:]...)}
}

func (r pickupRoute) send(kind byte, body []byte) {
	r.socket.incoming <- append(append([]byte{1, kind}, r.header...), body...)
	synctest.Wait()
}

func (r pickupRoute) exchange(t *testing.T, kind byte, body []byte, response byte) []byte {
	t.Helper()
	before := len(r.socket.recorded())
	r.send(kind, body)
	writes := r.socket.recorded()
	if len(writes) != before+1 || writes[before][1] != response || !bytes.HasPrefix(writes[before][frameHeader:], r.header) {
		t.Fatalf("missing or misrouted response to pickup event %x", kind)
	}
	return writes[before][frameHeader+len(r.header):]
}

func startReceiver(t *testing.T, service string, code pairing.Code) ([]byte, pairing.Receiver) {
	t.Helper()
	binding, err := pairing.NewContext(service, code.Slot())
	if err != nil {
		t.Fatal(err)
	}
	point, receiver, err := pairing.StartReceiver(binding, code)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(receiver.Destroy)
	return point, receiver
}

func TestReusablePickupAfterHalfHourAway(t *testing.T) {
	busy := refusedUpgrade(t, http.StatusServiceUnavailable, "")
	synctest.Test(t, func(t *testing.T) {
		const travel = 30 * time.Minute
		const grantSeconds = 45
		first, resumed := newPipe(), newPipe()
		first.automatic(grantSeconds)
		resumed.automatic(grantSeconds)
		pool, service := testPool(t, first, resumed)
		interruptReconnect(pool, busy)
		login := &pickupLogin{done: make(chan struct{}), ticket: func(string) (string, error) {
			return "account-ticket", nil
		}}
		pool.CurrentAccount = func() TicketSource { return login }
		owner := publish(t)
		generation, err := pool.Open(t.Context(), owner, service, share.ReusablePickup)
		if err != nil {
			t.Fatal(err)
		}
		code, err := owner.PairingCode(generation)
		if err != nil {
			t.Fatal(err)
		}
		lease := first.recorded()[1][requestHeader:]
		// The user leaves with the original digits. No foreground reads or
		// status polling can keep the lease alive or reveal a replacement.
		time.Sleep(travel / 2)
		synctest.Wait()
		first.incoming <- nil
		synctest.Wait()
		if len(resumed.recorded()) != 0 {
			t.Fatal("busy upgrade retried without backoff")
		}
		time.Sleep(travel / 2)
		synctest.Wait()
		if current, err := owner.PairingCode(generation); err != nil || current != code {
			t.Fatal("reconnection lost the original code", err)
		}
		ready, err := owner.Ready(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		point, receiver := startReceiver(t, pool.Directory.network.Service, code)
		route := resumed.route(lease, wire.AttemptID{1})
		proof, delivery, err := receiver.Initiate(route.exchange(t, incomingEvent, point, answerOp))
		if err != nil {
			t.Fatal(err)
		}
		defer delivery.Destroy()
		opened, err := delivery.Open(route.exchange(t, proofEvent, proof, deliverOp))
		if err != nil {
			t.Fatal(err)
		}
		defer opened.Destroy()
		if !opened.Accept(func(got link.Link) bool {
			return got.ShareID == ready.Capability.ShareID && bytes.Equal(got.ReadSecret, ready.Capability.ReadSecret)
		}) {
			t.Fatal("pickup did not grant access to the original share")
		}
		route.exchange(t, receiptEvent, opened.Receipt(), finishOp)
		if status := owner.PairingStatus(); status.Phase != share.PairingActive || status.Confirmed != 1 {
			t.Fatal("confirmed visit did not leave the reusable code active", status)
		}
	})
}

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
		point, receiver := startReceiver(t, pool.Directory.network.Service, code)
		lease := p.recorded()[1][requestHeader:]
		route := p.route(lease, wire.AttemptID{7})
		// The same slot with another token must never reach the offer.
		route.header[len(lease)-1] ^= 1
		route.send(incomingEvent, point)
		if len(p.recorded()) != 2 {
			t.Fatal("stale lease routed")
		}
		route.header[len(lease)-1] ^= 1
		proof, delivery, err := receiver.Initiate(route.exchange(t, incomingEvent, point, answerOp))
		if err != nil {
			t.Fatal(err)
		}
		defer delivery.Destroy()
		route.exchange(t, proofEvent, proof, deliverOp)
		route.send(proofEvent, proof)
		route.send(receiptEvent, make([]byte, len(proof)))
		writes := p.recorded()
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
