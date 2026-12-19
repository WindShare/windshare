package account

import (
	"context"
	"errors"
	"net/http"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

func TestProfileReviewSurvivesReloadAndFailedReadUntilChecked(t *testing.T) {
	cfg, issued := accountFixture(t)
	record := cachedRecord(issued)
	record.PendingEmail = PendingEmail{Address: "next@example.test", Challenge: Challenge{
		Mode: emailChallenge, ID: "delivered", DeliveryRevision: 1, ExpiresAt: uint64(cfg.Now().Unix()) + 60,
	}}
	store := &MemoryStore{record: record}
	cfg.Store = store
	var edits, reads int
	available := false
	cfg.Client = clientFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != ticketPath {
			edits++
		} else {
			reads++
			if available {
				return accountReply(t, http.StatusOK, issued), nil
			}
		}
		return nil, context.DeadlineExceeded
	})
	s := testService(t, cfg)
	ctx := t.Context()
	before, _ := s.Snapshot()
	check := func(want ProfileReview) {
		t.Helper()
		if err := s.ReloadSelection(ctx); err != nil {
			t.Fatal(err)
		}
		current, _ := s.Snapshot()
		if current.ProfileReview != want || current.Account != before.Account || current.Credential != before.Credential {
			t.Fatalf("review=%+v, want %+v on the original device", current.ProfileReview, want)
		}
	}
	if err := s.SetNickname(ctx, before.Account, "new"); remoteOutcome(err) != Unconfirmed {
		t.Fatal(err)
	}
	check(ProfileReview{Nickname: true})
	emailErr := s.ConfirmProfileEmail(ctx, before.Account, "delivered", "code")
	if remoteOutcome(emailErr) != Unconfirmed {
		t.Fatal(emailErr)
	}
	check(ProfileReview{Nickname: true, Email: true})
	pending, _ := s.Snapshot()
	original := ResolveCommandFailure(emailErr, pending)
	if original.Recovery != CheckChange {
		t.Fatalf("lost email review: %+v", original)
	}
	if err := s.RefreshProfile(ctx, before.Account, before.Credential); err == nil {
		t.Fatal("expected an inconclusive read")
	}
	check(ProfileReview{Nickname: true, Email: true})

	if _, err := store.Update(ctx, func(r Record) (Record, error) {
		r.PendingEmail.Challenge.ID = "replacement"
		r.PendingEmail.Challenge.DeliveryRevision++
		return r, nil
	}); err != nil {
		t.Fatal(err)
	}
	check(ProfileReview{Nickname: true})
	replaced, _ := s.Snapshot()
	if late := ResolveCommandFailure(emailErr, replaced); late.Attempt != original.Attempt || late.Recovery != "" {
		t.Fatalf("late receipt resurrected a retired delivery: %+v", late)
	}
	available = true
	if err := s.RefreshProfile(ctx, before.Account, before.Credential); err != nil {
		t.Fatal(err)
	}
	check(ProfileReview{})
	if edits != 2 || reads != 4 {
		t.Fatalf("reload or review replayed requests: edits=%d reads=%d", edits, reads)
	}
}

func TestProfileEvidenceFollowsOnlyTheSelectedDevice(t *testing.T) {
	cfg, issued := accountFixture(t)
	stored := cachedRecord(issued)
	store := &MemoryStore{record: stored}
	cfg.Store = fullAccountStore{store}
	confirmed := Profile{Revision: 3, Nickname: Nickname{Value: "Saved", NextChangeAt: cfg.Now().Unix() + 60}}
	cfg.Client = clientFunc(func(*http.Request) (*http.Response, error) {
		return accountReply(t, http.StatusOK, confirmed), nil
	})
	ctx := t.Context()
	s := testService(t, cfg)
	before, _ := s.Snapshot()
	err := s.SetNickname(ctx, before.Account, "Saved")
	if !errors.Is(err, syscall.ENOSPC) || remoteOutcome(err) != Confirmed {
		t.Fatalf("save: %v", err)
	}
	check := func(want Profile) {
		t.Helper()
		if err := s.ReloadSelection(ctx); err != nil {
			t.Fatal(err)
		}
		if current, _ := s.Snapshot(); current.Profile != want || current.ProfileReview != (ProfileReview{}) {
			t.Fatalf("unexpected visible profile: revision=%d review=%+v", current.Profile.Revision, current.ProfileReview)
		}
	}
	check(confirmed)
	replacement := cloneRecord(stored)
	replacement.Credential.ID[0] ^= 1
	replacement.Ticket = ""
	if _, err := store.Update(ctx, func(Record) (Record, error) { return replacement, nil }); err != nil {
		t.Fatal(err)
	}
	check(stored.Profile)
	if err := s.RefreshProfile(ctx, before.Account, before.Credential); !errors.Is(err, ErrSuperseded) {
		t.Fatalf("late read: %v", err)
	}
}

func TestProfileReviewEndsWhenCredentialChanges(t *testing.T) {
	cfg, issued := accountFixture(t)
	store := &MemoryStore{record: cachedRecord(issued)}
	cfg.Store = store
	cfg.Client = clientFunc(func(*http.Request) (*http.Response, error) { return nil, context.DeadlineExceeded })
	s := testService(t, cfg)
	ctx := t.Context()
	before, _ := s.Snapshot()
	err := s.SetNickname(ctx, before.Account, "new")
	if pending, _ := s.Snapshot(); !pending.ProfileReview.Nickname {
		t.Fatalf("missing pending read: %v", err)
	}
	if _, updateErr := store.Update(ctx, func(r Record) (Record, error) {
		r.Credential.ID[0] ^= 1
		r.Ticket = ""
		return r, nil
	}); updateErr != nil {
		t.Fatal(updateErr)
	}
	if reloadErr := s.ReloadSelection(ctx); reloadErr != nil {
		t.Fatal(reloadErr)
	}
	after, _ := s.Snapshot()
	receipt := ResolveCommandFailure(err, after)
	if after.ProfileReview != (ProfileReview{}) || receipt.Attempt.Outcome != Unconfirmed || !receipt.SelectionChanged || receipt.Recovery != CheckAccount {
		t.Fatalf("a new device inherited the old edit: %+v", receipt)
	}
}

func TestCodeExpiryWakesIdleObserversOnlyForActiveDelivery(t *testing.T) {
	cfg, issued := accountFixture(t)
	synctest.Test(t, func(t *testing.T) {
		cfg.Now = time.Now
		challenge := Challenge{ID: "initial", Mode: emailChallenge, DeliveryRevision: 1, ExpiresAt: uint64(time.Now().Unix()) + 10}
		store := &MemoryStore{record: Record{SetupSecret: issued.Secret, Registration: &RegistrationStep{Challenge: challenge}}}
		cfg.Store = store
		s := testService(t, cfg)
		synctest.Wait()
		before, _ := s.Snapshot()
		challenge.ID = "replacement"
		challenge.DeliveryRevision++
		challenge.ExpiresAt += 10
		if _, err := store.Update(t.Context(), func(r Record) (Record, error) {
			r.Registration = &RegistrationStep{Challenge: challenge}
			return r, nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := s.ReloadSelection(t.Context()); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		active, changed := s.Snapshot()
		if before.Equal(active) || active.Recovery != EnterEmailCode || active.Active {
			t.Fatal("replacement must publish without starting maintenance")
		}
		time.Sleep(11 * time.Second)
		synctest.Wait()
		select {
		case <-changed:
			t.Fatal("old delivery woke the active view")
		default:
		}
		time.Sleep(10 * time.Second)
		synctest.Wait()
		select {
		case <-changed:
		default:
			t.Fatal("expiry did not wake idle view")
		}
		if expired, _ := s.Snapshot(); expired.Recovery != RequestEmailCode || expired.EmailCodePending || expired.RegistrationCodeRevision != 0 {
			t.Fatal("expired delivery is still actionable")
		}
	})
}
