package pairing

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/core/pairing"
	"github.com/windshare/windshare/core/pairing/wire"
	"github.com/windshare/windshare/engine/internal/share"
)

func TestCancelledRegistrationReleasesOnlyItsLateReservation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newPipe()
		p.automatic(45)
		normal := p.reply
		var delayed []byte
		p.reply = func(data []byte) []byte {
			if data[1] == registerOp && binary.BigEndian.Uint32(data[frameHeader:]) == 3 {
				delayed = normal(data)
				return nil
			}
			return normal(data)
		}
		pool, target := testPool(t, p)
		keeper, owner := publish(t), publish(t)
		if _, err := pool.Open(t.Context(), keeper, target, share.SinglePickup); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { _, err := pool.Open(ctx, owner, target, share.SinglePickup); done <- err }()
		synctest.Wait()
		if owner.PairingStatus().Phase != share.PairingRegistering || delayed == nil {
			t.Fatal("missing pending request")
		}
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		synctest.Wait()
		reservation := bytes.Clone(delayed[requestHeader:])
		p.incoming <- delayed
		synctest.Wait()
		writes := p.recorded()
		if len(writes) != 4 || writes[3][1] != releaseOp || !bytes.Equal(writes[3][requestHeader:], reservation) {
			t.Fatal("late registration was not released")
		}
		if owner.PairingStatus().Phase != share.PairingClosed || keeper.PairingStatus().Phase != share.PairingActive || p.closed.Load() {
			t.Fatal("stale callback affected another lease")
		}
	})
}

func TestMissingRenewalReplyDoesNotSuspendSibling(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		old, fresh := newPipe(), newPipe()
		old.automatic(18)
		fresh.automatic(18)
		normal := old.reply
		old.reply = func(cmd []byte) []byte {
			if cmd[1] == renewOp && cmd[len(cmd)-1] == 1 {
				return nil
			}
			return normal(cmd)
		}
		pool, _ := testPool(t, old, fresh)
		target := selfHosted(pool)
		first, second := publish(t), publish(t)
		for _, owner := range []*share.Controller{first, second} {
			if _, err := pool.Open(t.Context(), owner, target, share.ReusablePickup); err != nil {
				t.Fatal(err)
			}
		}
		time.Sleep(19 * time.Second)
		synctest.Wait()
		if first.PairingStatus().Phase != share.PairingActive || second.PairingStatus().Phase != share.PairingActive || old.closed.Load() {
			t.Fatal("lost sibling on isolated renewal failure")
		}
		writes := fresh.recorded()
		if len(writes) != 1 || writes[0][1] != resumeOp || !bytes.Equal(writes[0][requestHeader:requestHeader+leaseBytes], old.recorded()[1][requestHeader:]) {
			t.Fatal("wrong lease migrated")
		}
	})
}

func TestPoolRenewsEachGrantAndRetiresLastUser(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newPipe()
		p.automatic(9)
		pool, _ := testPool(t, p)
		service := selfHosted(pool)
		first, second := publish(t), publish(t)
		synctest.Wait()
		if pool.active != nil || first.PairingStatus() != (share.PairingStatus{}) {
			t.Fatal("ordinary link caused pairing work")
		}
		ctx, cancel := context.WithCancel(t.Context())
		a, err := pool.Open(ctx, first, service, share.SinglePickup)
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		b, err := pool.Open(t.Context(), second, service, share.ReusablePickup)
		if err != nil {
			t.Fatal(err)
		}
		original, err := second.PairingCode(b)
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(47 * time.Second)
		synctest.Wait()
		if _, err := first.PairingCode(a); err != nil {
			t.Fatal("short grant was not renewed", err)
		}
		commands := p.recorded()
		if len(commands) < 10 || commands[4][1] != renewOp {
			t.Fatal("failed to renew both leases")
		}
		for i, cmd := range commands {
			if binary.BigEndian.Uint32(cmd[2:]) != uint32(i+1) {
				t.Fatal("control requests reordered")
			}
		}
		time.Sleep(73 * time.Second)
		synctest.Wait()
		if first.PairingStatus().Phase != share.PairingExpired || p.closed.Load() {
			t.Fatal("renewal changed window or closed a sibling")
		}
		if got, err := second.PairingCode(b); err != nil || got != original {
			t.Fatal("sibling changed after expiry", err)
		}
		second.ClosePairing(b)
		synctest.Wait()
		commands = p.recorded()
		if !p.closed.Load() || len(pool.active) != 0 || commands[len(commands)-1][1] != releaseOp {
			t.Fatal("last lease retained socket")
		}
	})
}

func TestResumeCountsLostRepliesAndPreservesOriginalWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		first, lost, retry := newPipe(), newPipe(), newPipe()
		first.automatic(45)
		retry.automatic(45)
		pool, target := testPool(t, first, lost, retry)
		owner := publish(t)
		id, err := pool.Open(t.Context(), owner, target, share.SinglePickup)
		if err != nil {
			t.Fatal(err)
		}
		code, err := owner.PairingCode(id)
		if err != nil {
			t.Fatal(err)
		}
		expires := owner.PairingStatus().ExpiresAt
		first.incoming <- nil
		synctest.Wait()
		if !owner.PairingStatus().Suspended || len(lost.recorded()) != 1 {
			t.Fatal("disconnected lease was not suspended")
		}
		if _, err := owner.PairingCode(id); !errors.Is(err, pairing.ErrInactive) {
			t.Fatal("revealed suspended code")
		}
		time.Sleep(replyTimeout + initialRetry)
		synctest.Wait()
		for i, p := range []*pipe{lost, retry} {
			commands := p.recorded()
			if len(commands) != 1 || commands[0][1] != resumeOp || binary.BigEndian.Uint32(commands[0][requestHeader+leaseBytes:]) != uint32(i+1) {
				t.Fatal("incorrect resume counter", i)
			}
		}
		if got, err := owner.PairingCode(id); err != nil || got != code || owner.PairingStatus().ExpiresAt != expires {
			t.Fatal("resume replaced offer", err)
		}
		if !first.closed.Load() || !lost.closed.Load() || retry.closed.Load() {
			t.Fatal("stale socket retained")
		}
		retry.reject(renewOp, byte(wire.LeaseLost))
		time.Sleep(31 * time.Second)
		synctest.Wait()
		if owner.PairingStatus().Phase != share.PairingLost || !retry.closed.Load() {
			t.Fatal("lost lease revived", owner.PairingStatus())
		}
	})
}

func TestRejectedAndReplacedOffersAreIndependent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newPipe()
		p.automatic(45)
		pool, _ := testPool(t, p)
		target := selfHosted(pool)
		keeper, owner := publish(t), publish(t)
		if _, err := pool.Open(t.Context(), keeper, target, share.SinglePickup); err != nil {
			t.Fatal(err)
		}
		id, err := pool.Open(t.Context(), owner, target, share.SinglePickup)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = pool.Open(t.Context(), owner, Source{}, share.ReusablePickup); !errors.Is(err, ErrService) {
			t.Fatal(err)
		}
		before, err := owner.PairingCode(id)
		if err != nil {
			t.Fatal("failed validation displaced an active code", err)
		}
		next, err := pool.Open(t.Context(), owner, target, share.ReusablePickup)
		if err != nil || id == next {
			t.Fatal(err)
		}
		owner.ClosePairing(id)
		if _, err = owner.PairingCode(id); err == nil {
			t.Fatal("old panel read replacement")
		}
		if code, err := owner.PairingCode(next); err != nil || code == before {
			t.Fatal("replacement changed by late close", err)
		}
		synctest.Wait()
		p.reject(registerOp, byte(wire.Full))
		if _, err = pool.Open(t.Context(), owner, target, share.SinglePickup); !errors.Is(err, ErrBusy) {
			t.Fatal(err)
		}
		if owner.PairingStatus().Phase != share.PairingFailed || keeper.PairingStatus().Phase != share.PairingActive {
			t.Fatal("full service failed unrelated lease or restored old code")
		}
		if _, err := owner.Ready(t.Context()); err != nil {
			t.Fatal(err)
		}
	})
}
