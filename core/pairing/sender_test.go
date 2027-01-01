package pairing

import (
	"bytes"
	"errors"
	"sync"
	"testing"

	"github.com/windshare/windshare/core/link"
)

func TestSenderLifecycle(t *testing.T) {
	sender := testSender(t, "https://example.org/team/pair", "042193605")
	assertDeliveryPrivate(t, sender)
	want := deliveryLink(t)

	t.Run("invalid request leaves sender available", func(t *testing.T) {
		wire, attempt, err := sender.Answer(nil)
		if !errors.Is(err, ErrInvalidRequest) || wire != nil || attempt != (SenderAttempt{}) {
			t.Fatal("invalid WSP1 created an attempt")
		}
	})

	t.Run("only the first bad proof counts", func(t *testing.T) {
		cA, _, attempt := startPairing(t, sender.password, sender)
		wrong := bytes.Clone(cA)
		wrong[0] ^= 1
		alias := attempt
		if auth, err := alias.Authenticate(wrong); !errors.Is(err, ErrAuthentication) || auth != (AuthenticatedAttempt{}) {
			t.Fatal("bad proof did not fail authentication")
		}
		if auth, err := attempt.Authenticate(cA); !errors.Is(err, ErrInactive) || auth != (AuthenticatedAttempt{}) {
			t.Fatal("repeated proof produced another authentication result")
		}
	})

	t.Run("local failure after authentication", func(t *testing.T) {
		cA, _, attempt := startPairing(t, sender.password, sender)
		auth, err := attempt.Authenticate(cA)
		if err != nil {
			t.Fatal(err)
		}
		proof := auth.session.proof
		invalid := want.Clone()
		invalid.Relays = nil
		if d, err := auth.Prepare(invalid); !errors.Is(err, link.ErrMalformedLink) || d != (PreparedDelivery{}) {
			t.Fatal("local encoding failure misclassified or released a delivery")
		}
		assertCleared(t, proof)
		if d, err := auth.Prepare(want); !errors.Is(err, ErrInactive) || d != (PreparedDelivery{}) {
			t.Fatal("failed encoding left a reusable attempt")
		}
	})

	t.Run("cancel before authentication", func(t *testing.T) {
		cA, _, attempt := startPairing(t, sender.password, sender)
		alias := attempt
		alias.Destroy()
		for _, closed := range []SenderAttempt{attempt, alias, {}} {
			closed.Destroy()
			if auth, err := closed.Authenticate(cA); !errors.Is(err, ErrInactive) || auth != (AuthenticatedAttempt{}) {
				t.Fatal("cancelled attempt verified a proof")
			}
		}
	})

	t.Run("cancel before preparation", func(t *testing.T) {
		cA, _, attempt := startPairing(t, sender.password, sender)
		auth, err := attempt.Authenticate(cA)
		if err != nil {
			t.Fatal(err)
		}
		proof := auth.session.proof
		alias := auth
		alias.Destroy()
		assertCleared(t, proof)
		for _, closed := range []AuthenticatedAttempt{auth, alias, {}} {
			closed.Destroy()
			if d, err := closed.Prepare(want); !errors.Is(err, ErrInactive) || d != (PreparedDelivery{}) {
				t.Fatal("cancelled attempt prepared a delivery")
			}
		}
	})

	t.Run("cancel before commit", func(t *testing.T) {
		_, prepared := prepare(t, sender.password, sender, want)
		p := prepared.ready.Load()
		cached, keys := p.cache.payload, p.cache.keys
		prepared.Destroy()
		assertCleared(t, p.wire, cached, keys.receipt, keys.recovery)
		if wire, next, err := prepared.Commit(); !errors.Is(err, ErrInactive) || wire != nil || next != (PendingReceipt{}) {
			t.Fatal("cancelled attempt committed")
		}
	})

	t.Run("cancel during preparation", func(t *testing.T) {
		cA, receiver, attempt := startPairing(t, sender.password, sender)
		auth, err := attempt.Authenticate(cA)
		if err != nil {
			t.Fatal(err)
		}
		proof := auth.session.proof
		var wg sync.WaitGroup
		wg.Go(auth.Destroy)
		prepared, err := auth.Prepare(want)
		wg.Wait()
		assertCleared(t, proof)
		if err != nil {
			if !errors.Is(err, ErrInactive) || prepared != (PreparedDelivery{}) {
				t.Fatal("cancelled preparation left a usable delivery")
			}
			return
		}
		wire, receipt, err := prepared.Commit()
		if err != nil {
			t.Fatal(err)
		}
		defer receipt.Destroy()
		opened, err := openDelivery(receiver, wire)
		if err != nil {
			t.Fatal(err)
		}
		defer opened.destroy()
		assertSameCapability(t, want, acceptDelivery(t, opened))
	})

	t.Run("concurrent transitions and late cleanup", func(t *testing.T) {
		cA, receiver, attempt := startPairing(t, sender.password, sender)
		assertDeliveryPrivate(t, attempt)
		auth := singleWinner(t, func() (AuthenticatedAttempt, error) {
			return attempt.Authenticate(cA)
		})
		attempt.Destroy()
		assertDeliveryPrivate(t, auth)
		proof := auth.session.proof
		prepared := singleWinner(t, func() (PreparedDelivery, error) {
			return auth.Prepare(want)
		})
		auth.Destroy()
		assertCleared(t, proof)
		assertDeliveryPrivate(t, prepared)
		var wire []byte
		receipt := singleWinner(t, func() (PendingReceipt, error) {
			frame, next, err := prepared.Commit()
			if err == nil {
				wire = frame
			} else if frame != nil {
				t.Error("losing callback released a frame")
			}
			return next, err
		})
		prepared.Destroy()
		defer receipt.Destroy()
		opened, err := openDelivery(receiver, wire)
		if err != nil {
			t.Fatal(err)
		}
		defer opened.destroy()
		assertSameCapability(t, want, acceptDelivery(t, opened))
		if !receipt.Confirm(opened.receipt()) {
			t.Fatal("stale cleanup revoked the winning delivery")
		}
	})

	t.Run("closing sender leaves existing attempts to owner", func(t *testing.T) {
		pA, receiver, err := sender.password.Start()
		if err != nil {
			t.Fatal(err)
		}
		defer receiver.Destroy()
		cA, _, attempt := startPairing(t, sender.password, sender)
		alias := sender
		alias.Destroy()
		for _, closed := range []Sender{sender, alias, {}} {
			closed.Destroy()
			if pB, a, err := closed.Answer(pA); !errors.Is(err, ErrInactive) || pB != nil || a != (SenderAttempt{}) {
				t.Fatal("closed sender answered a new request")
			}
		}
		auth, err := attempt.Authenticate(cA)
		if err != nil {
			t.Fatal(err)
		}
		auth.Destroy()
	})
}

func singleWinner[T comparable](t *testing.T, step func() (T, error)) T {
	t.Helper()
	var results [2]struct {
		next T
		err  error
	}
	var wg sync.WaitGroup
	for i := range results {
		wg.Go(func() { results[i].next, results[i].err = step() })
	}
	wg.Wait()
	winner, duplicate := results[0], results[1]
	if winner.err != nil {
		winner, duplicate = duplicate, winner
	}
	var zero T
	if winner.err != nil || winner.next == zero || !errors.Is(duplicate.err, ErrInactive) || duplicate.next != zero {
		t.Fatal("expected one transition and one inactive callback")
	}
	return winner.next
}
