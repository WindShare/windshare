package account

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"testing"
)

type selectionCountingStore struct {
	Store
	reads, updates int
}

func (s *selectionCountingStore) Load(ctx context.Context) (Record, error) {
	s.reads++
	return s.Store.Load(ctx)
}

func (s *selectionCountingStore) Update(ctx context.Context, apply func(Record) (Record, error)) (Record, error) {
	s.updates++
	return s.Store.Update(ctx, apply)
}

func TestSharedRegistrationCompletion(t *testing.T) {
	for _, timing := range []string{"before verify", "during verify", "during register"} {
		t.Run(timing, func(t *testing.T) {
			config, issued := accountFixture(t)
			ctx := t.Context()
			initial := Record{SetupSecret: issued.Secret}
			if timing != "during register" {
				initial.Registration = &RegistrationStep{Challenge: Challenge{ID: "sent", Mode: emailChallenge, DeliveryRevision: 1, ExpiresAt: uint64(config.Now().Unix()) + 120}}
			}
			config.Store = FileStore{Path: filepath.Join(t.TempDir(), "account.json")}
			if _, err := config.Store.Update(ctx, func(Record) (Record, error) { return initial, nil }); err != nil {
				t.Fatal(err)
			}
			// A later profile on the first persisted issuance must survive the second response.
			config.Client = clientFunc(func(*http.Request) (*http.Response, error) {
				current := issued
				current.Profile = Profile{Revision: 2, Email: "current@example.test"}
				return accountReply(t, http.StatusOK, current), nil
			})
			cli := testService(t, config)
			complete := func() {
				t.Helper()
				var err error
				if timing == "during register" {
					err = cli.Register(ctx)
				} else {
					err = cli.VerifyLatestEmailCode(ctx, "code")
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			store := &selectionCountingStore{Store: config.Store}
			config.Store = store
			requests := 0
			config.Client = clientFunc(func(*http.Request) (*http.Response, error) {
				requests++
				complete()
				return accountReply(t, http.StatusOK, issued), nil
			})
			desktop := testService(t, config)
			before, changed := desktop.Snapshot()
			if timing == "before verify" {
				complete()
			}
			var err error
			if timing == "during register" {
				err = desktop.Register(ctx)
			} else {
				err = desktop.VerifyEmailCodeForDelivery(ctx, before.RegistrationCodeRevision, "code")
			}
			status, _ := desktop.Snapshot()
			expected, _ := cli.Snapshot()
			if status.State != Ready || status.Account != expected.Account || status.Profile != expected.Profile || status.EmailCodePending || status.Recovery != "" {
				t.Fatalf("stale registration after completion: state=%s pending=%t advice=%s profile=%d", status.State, status.EmailCodePending, status.Recovery, status.Profile.Revision)
			}
			select {
			case <-changed:
			default:
				t.Fatal("completion did not notify observers")
			}
			switch timing {
			case "before verify":
				if !errors.Is(err, errAlreadyRegistered) || requests != 0 || store.reads != 2 || store.updates != 0 {
					t.Fatalf("unexpected preflight: err=%v requests=%d reads=%d updates=%d", err, requests, store.reads, store.updates)
				}
			default:
				if err != nil || requests != 1 || store.reads+store.updates != 3 {
					t.Fatalf("repeated or rejected the same issuance: err=%v requests=%d reads=%d updates=%d", err, requests, store.reads, store.updates)
				}
			}
		})
	}
}

func TestSharedProfileDeliveryReplacesStaleEditor(t *testing.T) {
	config, issued := accountFixture(t)
	ctx := t.Context()
	previous := cachedRecord(issued)
	original := Challenge{ID: "first", Mode: emailChallenge, DeliveryRevision: 1, ExpiresAt: uint64(config.Now().Unix()) + 120}
	previous.PendingEmail = PendingEmail{Address: "first@example.test", Challenge: original}
	latest := PendingEmail{Address: "new@example.test", Challenge: original}
	latest.Challenge.ID = "latest"
	latest.Challenge.DeliveryRevision++
	shared := &MemoryStore{record: previous}
	store := &selectionCountingStore{Store: shared}
	config.Store = store
	requests := 0
	config.Client = clientFunc(func(req *http.Request) (*http.Response, error) {
		requests++
		var edit emailEdit
		if err := json.NewDecoder(req.Body).Decode(&edit); err != nil || edit.Email != latest.Address || edit.Challenge != latest.Challenge.ID || edit.Code != "latest-code" {
			t.Fatal("submitted a stale verification")
		}
		return accountReply(t, http.StatusOK, Profile{Revision: 2, Email: latest.Address}), nil
	})
	desktop := testService(t, config)
	before, changed := desktop.Snapshot()
	if _, err := shared.Update(ctx, func(r Record) (Record, error) { r.PendingEmail = latest; return r, nil }); err != nil {
		t.Fatal(err)
	}
	err := desktop.ConfirmProfileEmail(ctx, before.Account, original.ID, "old-code")
	after, _ := desktop.Snapshot()
	receipt := ResolveCommandFailure(err, after)
	if receipt.Code != FailureSetupChanged || receipt.Attempt.Outcome != NotSubmitted || receipt.Recovery != EnterEmailCode || receipt.SelectionChanged {
		t.Fatalf("stale profile form: %+v", receipt)
	}
	if after.PendingEmail != latest || store.reads != 2 || store.updates != 0 || requests != 0 {
		t.Fatalf("replacement missing or old form submitted: challenge=%q requests=%d reads=%d writes=%d", after.PendingEmail.Challenge.ID, requests, store.reads, store.updates)
	}
	select {
	case <-changed:
	default:
		t.Fatal("stale profile form was not notified")
	}
	if err := desktop.ConfirmProfileEmail(ctx, after.Account, latest.Challenge.ID, "latest-code"); err != nil || requests != 1 {
		t.Fatalf("new delivery unusable: err=%v requests=%d", err, requests)
	}
}

func TestExpiredProfileReplacementRequiresAnotherEmail(t *testing.T) {
	cfg, issued := accountFixture(t)
	record := cachedRecord(issued)
	record.PendingEmail = profileDelivery(cfg, "replacement", 2)
	record.PendingEmail.Challenge.ExpiresAt = uint64(cfg.Now().Unix())
	cfg.Store = &MemoryStore{record: record}
	cfg.Client = clientFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("submitted an obsolete code")
		return nil, nil
	})
	service := testService(t, cfg)
	before, _ := service.Snapshot()
	err := service.ConfirmProfileEmail(t.Context(), before.Account, "original", "old-code")
	after, _ := service.Snapshot()
	receipt := ResolveCommandFailure(err, after)
	if receipt.Code != FailureEmailCodeRejected || receipt.Recovery != RequestEmailCode || receipt.Attempt.Outcome != NotSubmitted {
		t.Fatalf("offered an expired replacement: %+v", receipt)
	}
}

func TestSharedRegistrationChallengeFollowsSetup(t *testing.T) {
	config, issued := accountFixture(t)
	ctx := t.Context()
	expires := uint64(config.Now().Unix()) + 120
	work := Challenge{Mode: workChallenge, ID: "work", Bits: 8, ExpiresAt: expires}
	email := Challenge{Mode: emailChallenge, DeliveryRevision: 1, ID: "first", ExpiresAt: expires}
	shared := &MemoryStore{record: Record{SetupSecret: issued.Secret, Registration: &RegistrationStep{Challenge: work}}}
	config.Store = shared
	requests := 0
	config.Client = clientFunc(func(req *http.Request) (*http.Response, error) {
		requests++
		var input struct{ Challenge, Solution string }
		if err := json.NewDecoder(req.Body).Decode(&input); err != nil || input.Challenge != "latest" || input.Solution != "latest-code" {
			t.Fatal("new code did not use the latest delivery")
		}
		return accountReply(t, http.StatusOK, issued), nil
	})
	desktop := testService(t, config)
	replace := func(challenge Challenge) {
		t.Helper()
		if _, err := shared.Update(ctx, func(r Record) (Record, error) {
			r.Registration = &RegistrationStep{Challenge: challenge}
			return r, nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, step := range []struct {
		challenge Challenge
		state     State
		action    RecoveryAction
	}{
		{email, EmailRequired, EnterEmailCode},
		{work, RegistrationRequired, ""},
		{email, EmailRequired, EnterEmailCode},
	} {
		replace(step.challenge)
		if step.state == RegistrationRequired {
			err := desktop.VerifyEmailCodeForDelivery(ctx, email.DeliveryRevision, "obsolete")
			current, _ := desktop.Snapshot()
			if got := ResolveCommandFailure(err, current); got.Recovery != RestartRegistration || got.Attempt.Outcome != NotSubmitted {
				t.Fatalf("offered an email code for a work challenge: %+v", got)
			}
		} else if err := desktop.ReloadSelection(ctx); err != nil {
			t.Fatal(err)
		}
		status, _ := desktop.Snapshot()
		if status.State != step.state || status.Recovery != step.action || requests != 0 {
			t.Fatalf("state=%s advice=%s requests=%d", status.State, status.Recovery, requests)
		}
	}
	cli := testService(t, config)
	email.ID = "latest"
	email.DeliveryRevision++
	replace(email)
	if err := cli.VerifyLatestEmailCode(ctx, "latest-code"); err != nil || requests != 1 {
		t.Fatalf("latest code: err=%v requests=%d", err, requests)
	}
}

func TestLateRegistrationCannotDisplaceNewEmailPrompt(t *testing.T) {
	config, issued := accountFixture(t)
	ctx := t.Context()
	expires := uint64(config.Now().Unix()) + 120
	email := Challenge{Mode: emailChallenge, DeliveryRevision: 1, ID: "new-code", ExpiresAt: expires}
	store := &MemoryStore{record: Record{SetupSecret: issued.Secret}}
	config.Store = store
	config.Client = clientFunc(func(*http.Request) (*http.Response, error) {
		return accountReply(t, http.StatusOK, email), nil
	})
	cli := testService(t, config)
	config.Client = clientFunc(func(*http.Request) (*http.Response, error) {
		if _, err := cli.RequestEmail(ctx, "new@example.test"); err != nil {
			t.Fatal(err)
		}
		return accountReply(t, http.StatusPreconditionRequired, fault{Kind: "verification", Challenge: Challenge{
			Mode: workChallenge, ID: "stale-work", Bits: 8, ExpiresAt: expires,
		}}), nil
	})
	desktop := testService(t, config)
	err := desktop.Register(ctx)
	status, _ := desktop.Snapshot()
	receipt := ResolveCommandFailure(err, status)
	if status.State != EmailRequired || status.registrationCodeID != email.ID || status.Recovery != EnterEmailCode ||
		receipt.Attempt.Outcome != Rejected || receipt.Code != FailureSetupChanged || receipt.Recovery != EnterEmailCode {
		t.Fatalf("late prompt reset a delivered code: state=%s recovery=%s receipt=%+v", status.State, status.Recovery, receipt)
	}
}

func TestConfirmedEditAdoptsConcurrentSelectionWithoutReread(t *testing.T) {
	config, issued := accountFixture(t)
	ctx := t.Context()
	other := otherAccount(t, config, issued)
	shared := &MemoryStore{record: cachedRecord(issued)}
	store := &selectionCountingStore{Store: shared}
	config.Store = store
	config.Client = clientFunc(func(*http.Request) (*http.Response, error) {
		_, err := shared.Update(ctx, func(Record) (Record, error) { return cachedRecord(other), nil })
		return accountReply(t, http.StatusOK, Profile{Revision: 1, Nickname: Nickname{Value: "Alice"}}), err
	})
	desktop := testService(t, config)
	existing := desktop.NewShareAuthorization(ctx)
	defer existing.Close()
	before, _ := desktop.Snapshot()
	err := desktop.SetNickname(ctx, before.Account, "Alice")
	after, _ := desktop.Snapshot()
	receipt := ResolveCommandFailure(err, after)
	if after.Account == before.Account || after.State != Ready || after.Profile.Nickname.Value != "" || after.Failure.Code != "" || store.reads != 3 || store.updates != 1 {
		t.Fatalf("new selection missing or overwritten: changed=%t state=%s reads=%d updates=%d", after.Account != before.Account, after.State, store.reads, store.updates)
	}
	if !errors.Is(err, ErrSuperseded) || receipt.Attempt != (Attempt{Operation: CommandNickname, Outcome: Confirmed}) || !receipt.SelectionChanged || receipt.Recovery != CheckAccount {
		t.Fatalf("lost edit result: %+v", receipt)
	}
	newShare := desktop.NewShareAuthorization(ctx)
	defer newShare.Close()
	requireBearer(t, &Source{share: existing, address: "primary"}, issued.Ticket)
	requireBearer(t, &Source{share: newShare, address: "primary"}, other.Ticket)
}
