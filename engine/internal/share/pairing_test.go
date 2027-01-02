package share

import (
	"context"
	"crypto/ed25519"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/core/link"
	"github.com/windshare/windshare/core/pairing"
	"github.com/windshare/windshare/engine/internal/task"
)

func pairingController(t *testing.T, now func() time.Time) (*Controller, pairing.Context) {
	t.Helper()
	c := NewController()
	if _, err := c.BeginPairing(SinglePickup); !errors.Is(err, pairing.ErrInactive) {
		t.Fatal("pairing accepted before first publication")
	}
	control := task.Control{
		Now:          now,
		WhileRunning: func(decide func()) bool { decide(); return true },
		Stop: func(reason task.StopReason) {
			if reason != task.ShareIdleExpired {
				t.Errorf("unexpected stop: %v", reason)
			}
		},
	}
	c.activity.publish(t.Context(), Dependencies{Control: control}, Request{IdlePolicy: IdlePolicy{configured: time.Hour}}, nil)
	capability, err := link.NewSenderAuthenticated(make([]byte, link.ReadSecretBytes), make([]byte, ed25519.PublicKeySize), []string{"https://relay.example"})
	if err != nil {
		t.Fatal(err)
	}
	c.publish(Ready{Capability: capability}, nil)
	t.Cleanup(c.activity.stop)
	slot, err := pairing.ParseSlot("001")
	if err != nil {
		t.Fatal(err)
	}
	binding, err := pairing.NewContext("https://share.example/pair", slot)
	if err != nil {
		t.Fatal(err)
	}
	return c, binding
}

func TestReusablePickupReportsOnlyRealIdleDeadline(t *testing.T) {
	now := time.Now().Round(0)
	c, binding := pairingController(t, func() time.Time { return now })
	activatePickup(t, c, binding, ReusablePickup)
	deadline := now.Add(time.Hour)
	now = now.Add(time.Second)
	if status := c.PairingStatus(); !status.IdleExpiresAt.Equal(deadline) || !status.ExpiresAt.IsZero() {
		t.Fatal("pickup should neither renew the share nor add its own timeout", status)
	}
	if !c.activity.BeginRequest() || !c.PairingStatus().IdleExpiresAt.IsZero() {
		t.Fatal("in-flight transfer was shown as idle")
	}
	c.activity.EndRequest()
	if !c.PairingStatus().IdleExpiresAt.Equal(now.Add(time.Hour)) {
		t.Fatal("new visit not reflected in pickup status")
	}
}

func TestPairingRequiresPortablePublication(t *testing.T) {
	c := NewController()
	route := "https://relay.example/?token=" + strings.Repeat("a", link.MaximumPortableBytes)
	capability, err := link.NewSenderAuthenticated(make([]byte, link.ReadSecretBytes), make([]byte, ed25519.PublicKeySize), []string{route})
	if err != nil {
		t.Fatal(err)
	}
	c.publish(Ready{Capability: capability}, nil)
	if _, err := c.BeginPairing(SinglePickup); !errors.Is(err, link.ErrMalformedLink) || c.activity.pairing != nil {
		t.Fatal("oversized authority initiated a registration", err)
	}
	if _, err := c.Ready(t.Context()); err != nil {
		t.Fatal("pickup rejection changed publication", err)
	}
}

func TestPairingRechecksIdleAtCommitAfterProofVerification(t *testing.T) {
	now := time.Now()
	c, binding := pairingController(t, func() time.Time { return now })
	_, lease := activatePickup(t, c, binding, SinglePickup)
	pA, receiver, err := pairing.StartReceiver(binding, lease.Code())
	if err != nil {
		t.Fatal(err)
	}
	defer receiver.Destroy()
	attempt, err := lease.Reserve(pA)
	if err != nil {
		t.Fatal(err)
	}
	pB, err := attempt.ReleaseAnswer()
	if err != nil {
		t.Fatal(err)
	}
	cA, delivery, err := receiver.Initiate(pB)
	if err != nil {
		t.Fatal(err)
	}
	defer delivery.Destroy()

	// Cross just the idle deadline while the final decision waits for
	// task.mu. Both the offer and the handshake still have time left.
	a := &c.activity
	a.status.Timeout = time.Second
	a.control.WhileRunning = func(decide func()) bool {
		if a.pairing.attempts[attempt.id].phase == preparingDelivery {
			now = now.Add(time.Second)
		}
		decide()
		return true
	}
	if wire, err := attempt.Commit(cA); wire != nil || !errors.Is(err, pairing.ErrInactive) || !a.stopped {
		t.Fatal("verified session escaped idle expiry during commit")
	}
}

func activatePickup(t *testing.T, c *Controller, binding pairing.Context, mode PairingMode) (PairingOffer, PairingLease) {
	t.Helper()
	offer, err := c.BeginPairing(mode)
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := offer.Prepare(binding)
	if err != nil {
		t.Fatal(err)
	}
	lease, err := prepared.Activate(time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	return offer, lease
}

func TestPairingChargesOnlyReleasedChallengesAndNeverOverbooks(t *testing.T) {
	now := time.Now().Round(0)
	c, binding := pairingController(t, func() time.Time { return now })
	// The same valid public WSP1 can open independent sender attempts.
	// Reuse it so these accounting tests need only one receiver derivation.
	code, err := pairing.NewCode(binding.Slot())
	if err != nil {
		t.Fatal(err)
	}
	pA, receiver, err := pairing.StartReceiver(binding, code)
	if err != nil {
		t.Fatal(err)
	}
	receiver.Destroy()
	for _, tc := range []struct {
		mode  PairingMode
		limit int
	}{{SinglePickup, 3}, {ReusablePickup, 10}} {
		_, lease := activatePickup(t, c, binding, tc.mode)
		if _, err := lease.Reserve(nil); !errors.Is(err, pairing.ErrInvalidRequest) {
			t.Fatal("invalid WSP1 was accepted")
		}
		reserve := func() PairingAttempt {
			t.Helper()
			a, err := lease.Reserve(pA)
			if err != nil {
				t.Fatal(err)
			}
			return a
		}
		busy := func() {
			t.Helper()
			if _, err := lease.Reserve(pA); !errors.Is(err, ErrPairingBusy) {
				t.Fatalf("reservation should have been refused: %v", err)
			}
		}
		a, b := reserve(), reserve()
		busy()
		a.Cancel()
		a.Cancel()
		now = now.Add(PairingHandshakeTimeout)
		if wire, err := b.ReleaseAnswer(); wire != nil || !errors.Is(err, pairing.ErrInactive) || c.PairingStatus().Failures != 0 {
			t.Fatal("unsent WSP2 cost a failure or survived timeout")
		}
		for n := 1; n <= tc.limit; n++ {
			a := reserve()
			if n == tc.limit {
				busy()
			}
			if wire, err := a.ReleaseAnswer(); len(wire) == 0 || err != nil {
				t.Fatal("expected WSP2", err)
			}
			if wire, err := a.ReleaseAnswer(); wire != nil || !errors.Is(err, pairing.ErrInactive) {
				t.Fatal("released a duplicate WSP2")
			}
			switch n {
			case 1:
				now = now.Add(PairingHandshakeTimeout)
			case 2:
				lease.Suspend()
				lease, err = lease.Resume(time.Hour)
				if err != nil {
					t.Fatal(err)
				}
			default:
				if _, err := a.Commit(nil); !errors.Is(err, pairing.ErrAuthentication) {
					t.Fatal("malformed proof did not settle", err)
				}
			}
			a.Cancel()
			if _, err := a.Commit(nil); !errors.Is(err, pairing.ErrInactive) {
				t.Fatal("late proof revived attempt")
			}
			status := c.PairingStatus()
			if status.Failures != n {
				t.Fatalf("failure count = %d, want %d", status.Failures, n)
			}
			if n < tc.limit {
				busy()
				if !status.RetryAt.After(now) {
					t.Fatal("failure did not impose backoff")
				}
				now = status.RetryAt
			}
		}
		if c.PairingStatus().Phase != PairingExhausted || lease.Code() != (pairing.Code{}) || !c.activity.BeginRequest() {
			t.Fatal("exhaustion must stop just this code")
		}
		c.activity.EndRequest()
	}
}

func TestPairingSharesSchedulerButNotVisits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, binding := pairingController(t, time.Now)
		a := &c.activity
		if delay, ok := a.nextCheck(); !ok || delay != maxIdleCheckDelay || a.pairing != nil {
			t.Fatal("ordinary publication acquired pairing state or changed its timer")
		}
		if !a.BeginRequest() {
			t.Fatal("real read refused")
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go a.watch(ctx, nil)
		synctest.Wait()
		_, lease := activatePickup(t, c, binding, SinglePickup)
		time.Sleep(2*time.Minute - time.Nanosecond)
		if lease.Code() == (pairing.Code{}) {
			t.Fatal("early expiry")
		}
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		a.mu.Lock()
		expired := a.pairing.status.Phase == PairingExpired && a.pairing.code == (pairing.Code{})
		a.mu.Unlock()
		if !expired {
			t.Fatal("in-flight read suppressed the pickup deadline")
		}
		a.EndRequest()
	})
}

func TestPairingLeaseDeadlineFencesWakeAndLateRenewals(t *testing.T) {
	now := time.Now().Round(0)
	c, binding := pairingController(t, func() time.Time { return now })
	offer, original := activatePickup(t, c, binding, ReusablePickup)
	original.Suspend()
	const grant = 45 * time.Second
	resumed, err := original.Resume(grant)
	if err != nil {
		t.Fatal(err)
	}
	original.Lost()
	if err := original.Renew(time.Hour); !errors.Is(err, pairing.ErrInactive) {
		t.Fatal("stale renewal extended new epoch")
	}
	if _, err := c.PairingCode(offer.Generation()); err != nil {
		t.Fatal("stale loss retired new epoch")
	}
	now = now.Add(grant)
	if err := resumed.Renew(grant); !errors.Is(err, pairing.ErrInactive) {
		t.Fatal("late reply revived expired lease")
	}
	if _, err := c.PairingCode(offer.Generation()); !errors.Is(err, pairing.ErrInactive) || c.PairingStatus().Phase != PairingLost {
		t.Fatal("wake exposed expired code", err)
	}
}

func TestPairingReplacementAndWakeFenceAsyncResults(t *testing.T) {
	now := time.Now()
	c, binding := pairingController(t, func() time.Time { return now })
	stale, err := c.BeginPairing(SinglePickup)
	if err != nil {
		t.Fatal(err)
	}
	pending, err := stale.Prepare(binding)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stale.Prepare(binding); !errors.Is(err, pairing.ErrInactive) {
		t.Fatal("reserved slot bound twice")
	}
	offer, first := activatePickup(t, c, binding, SinglePickup)
	firstCode := first.Code()
	if _, err := pending.Activate(time.Hour); !errors.Is(err, pairing.ErrInactive) {
		t.Fatal("late registration replaced active lease")
	}
	stale.Close()
	offer.RegistrationFailed(PairingUnavailable)
	if first.Code() != firstCode || firstCode == (pairing.Code{}) {
		t.Fatal("stale failure closed an active code")
	}
	first.Suspend()
	replacement, second := activatePickup(t, c, binding, ReusablePickup)
	offer.Close()
	if _, err := first.Resume(time.Hour); !errors.Is(err, pairing.ErrInactive) || first.Code() != (pairing.Code{}) || second.Code() == firstCode {
		t.Fatal("replacement did not withdraw previous lease")
	}
	replacement.Close()
	if _, err := replacement.Prepare(binding); !errors.Is(err, pairing.ErrInactive) || second.Code() != (pairing.Code{}) {
		t.Fatal("closed offer reactivated")
	}
	failed, err := c.BeginPairing(SinglePickup)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := failed.Prepare(pairing.Context{}); err == nil || c.PairingStatus().Phase != PairingFailed {
		t.Fatal("failed registration remained live")
	}
	_, third := activatePickup(t, c, binding, SinglePickup)
	third.Suspend()
	now = now.Add(2 * time.Minute)
	if _, err := third.Resume(time.Hour); !errors.Is(err, pairing.ErrInactive) || c.PairingStatus().Phase != PairingExpired {
		t.Fatal("resume extended the original deadline")
	}
	_, fourth := activatePickup(t, c, binding, ReusablePickup)
	now = now.Add(58 * time.Minute)
	if fourth.Code() != (pairing.Code{}) || !c.activity.stopped {
		t.Fatal("wall clock jump bypassed idle expiry")
	}
}
