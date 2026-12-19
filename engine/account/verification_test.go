package account

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"syscall"
	"testing"
	"time"
)

type toggleWriteStore struct {
	Store
	full bool
}

func (s *toggleWriteStore) Update(ctx context.Context, apply func(Record) (Record, error)) (Record, error) {
	if s.full {
		return fullAccountStore{s.Store}.Update(ctx, apply)
	}
	return s.Store.Update(ctx, apply)
}

func TestVerificationReplacementSurvivesFailedWrite(t *testing.T) {
	config, issued := accountFixture(t)
	now := uint64(config.Now().Unix())
	original := Challenge{ID: "old", Mode: emailChallenge, DeliveryRevision: 1, ExpiresAt: now + 120}
	store := &toggleWriteStore{Store: &MemoryStore{record: Record{SetupSecret: issued.Secret, Registration: &RegistrationStep{Challenge: original}}}, full: true}
	config.Store = store
	calls := 0
	config.Client = clientFunc(func(*http.Request) (*http.Response, error) {
		calls++
		return accountReply(t, http.StatusPreconditionRequired, fault{Kind: "verification", Challenge: Challenge{Mode: emailChallenge, ExpiresAt: now + 300}}), nil
	})
	service := testService(t, config)
	err := service.VerifyLatestEmailCode(t.Context(), "wrong")
	issue := DescribeFailure(err)
	if !errors.Is(err, syscall.ENOSPC) || !errors.Is(err, errEmailCodeRejected) || issue.Code != FailureEmailCodeRejected || issue.Storage.Kind != StorageFull {
		t.Fatalf("lost rejection or storage failure: %+v", issue)
	}
	if err := service.ReloadSelection(t.Context()); err != nil {
		t.Fatal(err)
	}
	if status, _ := service.Snapshot(); status.EmailCodePending {
		t.Fatal("reload restored a replaced code")
	}
	if err := service.VerifyLatestEmailCode(t.Context(), "old"); !errors.Is(err, errEmailRequired) || calls != 1 {
		t.Fatalf("old code was reused: %v, calls=%d", err, calls)
	}
}

func TestRegistrationRetirementSurvivesRestoredSteps(t *testing.T) {
	cfg, issued := accountFixture(t)
	ctx := t.Context()
	original := registrationWithCode(cfg, issued)
	code := original.registrationChallenge()
	prompt := Challenge{Mode: emailChallenge, ExpiresAt: code.ExpiresAt}
	work := Challenge{Mode: workChallenge, ID: "work", Bits: 8, ExpiresAt: code.ExpiresAt}
	store := &MemoryStore{record: original}
	cfg.Store = store
	requests := 0
	cfg.Client = clientFunc(func(*http.Request) (*http.Response, error) {
		requests++
		return accountReply(t, http.StatusPreconditionRequired, fault{Kind: "verification", Challenge: prompt}), nil
	})
	s := testService(t, cfg)
	if err := s.VerifyLatestEmailCode(ctx, "exhausted"); !errors.Is(err, errEmailCodeRejected) {
		t.Fatal(err)
	}

	restore := func(record Record, state State, action RecoveryAction) {
		t.Helper()
		if _, err := store.Update(ctx, func(Record) (Record, error) { return record, nil }); err != nil {
			t.Fatal(err)
		}
		if err := s.ReloadSelection(ctx); err != nil {
			t.Fatal(err)
		}
		snap, _ := s.Snapshot()
		if snap.State != state || snap.Recovery != action || snap.EmailCodePending != (action == EnterEmailCode) {
			t.Fatalf("restored %q: state=%s recovery=%s pending=%t", record.registrationChallenge().Mode, snap.State, snap.Recovery, snap.EmailCodePending)
		}
	}

	// The prompt from before delivery has no retirement history.
	step := Record{SetupSecret: original.SetupSecret, Registration: &RegistrationStep{Challenge: prompt}}
	restore(step, EmailRequired, RequestEmailCode)
	restore(original, EmailRequired, RequestEmailCode)
	if err := s.VerifyEmailCodeForDelivery(ctx, code.DeliveryRevision, "obsolete"); !errors.Is(err, errEmailRequired) || requests != 1 {
		t.Fatalf("retired delivery submitted: %v, requests=%d", err, requests)
	}

	step.Registration = nil
	restore(step, Pending, "")
	restore(original, Pending, "")
	step.Registration = &RegistrationStep{Challenge: work}
	restore(step, RegistrationRequired, "")
	restore(original, RegistrationRequired, "")

	newer := code
	newer.ID, newer.DeliveryRevision = "newer", code.DeliveryRevision+1
	restore(Record{SetupSecret: original.SetupSecret, Registration: &RegistrationStep{Challenge: newer}}, EmailRequired, EnterEmailCode)
	restore(step, RegistrationRequired, "")
	restore(original, RegistrationRequired, "")
	original.SetupSecret = "another-setup"
	restore(original, EmailRequired, EnterEmailCode)
}

func TestRegistrationRetirementSurvivesDeliveryCheckpoint(t *testing.T) {
	cfg, issued := accountFixture(t)
	ctx := t.Context()
	const retired, laterRetirement, current = 1, 2, 3
	next := profileDelivery(cfg, "current", current).Challenge
	disk := &MemoryStore{record: Record{SetupSecret: issued.Secret, RetiredDeliveryRevision: retired}}
	store := &toggleWriteStore{Store: disk}
	cfg.Store = store
	cfg.Client = clientFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == registrationEmailPath {
			store.full = true
			return accountReply(t, http.StatusOK, next), nil
		}
		// Another writer can learn about a prior rejection while the same
		// delivered code is being checked. The retry still belongs to that code.
		if _, err := disk.Update(ctx, func(saved Record) (Record, error) {
			if saved.registrationChallenge() != next || saved.RetiredDeliveryRevision != retired {
				t.Fatal("checkpoint lost the delivery or its retirement history")
			}
			saved.RetiredDeliveryRevision = laterRetirement
			return saved, nil
		}); err != nil {
			t.Fatal(err)
		}
		return accountReply(t, http.StatusPreconditionRequired, fault{Kind: "verification", Challenge: next}), nil
	})
	s := testService(t, cfg)
	// Only the running service still knows the earlier delivery was rejected.
	if _, err := disk.Update(ctx, func(Record) (Record, error) { return Record{SetupSecret: issued.Secret}, nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RequestEmail(ctx, "new@example.test"); !errors.Is(err, syscall.ENOSPC) {
		t.Fatalf("expected unsaved delivery: %v", err)
	}
	store.full = false
	if err := s.VerifyEmailCodeForDelivery(ctx, next.DeliveryRevision, "typo"); !errors.Is(err, errEmailCodeIncorrect) {
		t.Fatalf("expected a retry on the current code: %v", err)
	}
	saved, err := disk.Load(ctx)
	if err != nil || saved.registrationChallenge() != next || saved.RetiredDeliveryRevision != laterRetirement {
		t.Fatalf("retry: delivery=%d retired=%d err=%v", saved.registrationChallenge().DeliveryRevision, saved.RetiredDeliveryRevision, err)
	}
}

func TestUnsavedDeliveryBelongsToOneVerification(t *testing.T) {
	for _, profile := range []bool{false, true} {
		name := "registration"
		if profile {
			name = "profile"
		}
		t.Run(name, func(t *testing.T) {
			config, issued := accountFixture(t)
			delivered := Challenge{ID: "new", Mode: emailChallenge, DeliveryRevision: 1, ExpiresAt: uint64(config.Now().Unix()) + 120}
			old := delivered
			old.ID = "old"
			delivered.DeliveryRevision++
			const target = "new@example.test"
			original := Record{Issuer: base64.RawURLEncoding.EncodeToString(config.Root[:]), SetupSecret: issued.Secret, Registration: &RegistrationStep{Challenge: old}}
			if profile {
				original = cachedRecord(issued)
				original.PendingEmail = PendingEmail{Address: "old@example.test", Challenge: old}
			}
			store := &toggleWriteStore{Store: &MemoryStore{record: original}, full: true}
			config.Store = store
			calls := 0
			config.Client = clientFunc(func(request *http.Request) (*http.Response, error) {
				calls++
				switch request.URL.Path {
				case "/v1/accounts/email":
					return accountReply(t, http.StatusOK, delivered), nil
				case "/v1/accounts/profile/email":
					return accountReply(t, http.StatusOK, PendingEmail{Address: target, Challenge: delivered}), nil
				}
				// The checkpoint must precede the request and must never contain the answer.
				saved, err := store.Load(request.Context())
				if err != nil || verificationOf(saved).challenge() != delivered || saved.Registration != nil && saved.Registration.WorkSolution != "" {
					t.Fatalf("wrong checkpoint before verification: %v", err)
				}
				var input struct{ Challenge string }
				if err := json.NewDecoder(request.Body).Decode(&input); err != nil || input.Challenge != delivered.ID {
					t.Fatalf("submitted stale challenge: %v", err)
				}
				if profile {
					return accountReply(t, http.StatusOK, Profile{Revision: 2, Email: target}), nil
				}
				return accountReply(t, http.StatusOK, issued), nil
			})
			s := testService(t, config)
			before, _ := s.Snapshot()
			send := func() error {
				if profile {
					return s.RequestProfileEmail(t.Context(), before.Account, target)
				}
				_, err := s.RequestEmail(t.Context(), target)
				return err
			}
			err := send()
			if !errors.Is(err, syscall.ENOSPC) {
				t.Fatal(err)
			}
			if err := s.ReloadSelection(t.Context()); err != nil {
				t.Fatal(err)
			}
			pending, _ := s.Snapshot()
			if profile && pending.PendingEmail.Challenge != delivered || !profile && !pending.EmailCodePending {
				t.Fatal("delivery lost after reload")
			}
			if receipt := ResolveCommandFailure(err, pending); receipt.Recovery != UseSessionCode || receipt.Attempt.Outcome != Confirmed {
				t.Fatalf("lost delivery receipt: %+v", receipt)
			}
			verify := func() error {
				if profile {
					return s.ConfirmProfileEmail(t.Context(), before.Account, delivered.ID, "ok")
				}
				return s.VerifyEmailCodeForDelivery(t.Context(), pending.RegistrationCodeRevision, "ok")
			}
			for _, retry := range []func() error{verify, verify, send} {
				err := retry()
				current, _ := s.Snapshot()
				receipt := ResolveCommandFailure(err, current)
				if !errors.Is(err, syscall.ENOSPC) || calls != 1 || receipt.Attempt.Outcome != NotSubmitted || receipt.Recovery != UseSessionCode {
					t.Fatalf("failed checkpoint: %+v, calls=%d", receipt, calls)
				}
			}
			store.full = false
			err = verify()
			if err != nil || calls != 2 {
				t.Fatalf("verification failed: %v, requests=%d", err, calls)
			}
			after, _ := testService(t, config).Snapshot()
			if after.EmailCodePending || after.PendingEmail.Address != "" || after.Account == "" || profile && after.Profile.Email != target {
				t.Fatal("obsolete challenge survived verification")
			}
		})
	}
}

func TestDeliveryAdviceExpiresWithTheOriginalChallenge(t *testing.T) {
	config, issued := accountFixture(t)
	now := config.Now()
	config.Now = func() time.Time { return now }
	store := &MemoryStore{record: Record{Issuer: base64.RawURLEncoding.EncodeToString(config.Root[:]), SetupSecret: issued.Secret}}
	config.Store = fullAccountStore{store}
	challenge := Challenge{ID: "new", Mode: emailChallenge, DeliveryRevision: 1, ExpiresAt: uint64(now.Unix()) + 60}
	config.Client = clientFunc(func(*http.Request) (*http.Response, error) { return accountReply(t, http.StatusOK, challenge), nil })
	service := testService(t, config)
	_, err := service.RequestEmail(t.Context(), "a@example.test")
	if !errors.Is(err, syscall.ENOSPC) {
		t.Fatal(err)
	}
	check := func(want RecoveryAction) {
		t.Helper()
		snapshot, _ := service.Snapshot()
		receipt := ResolveCommandFailure(err, snapshot)
		if receipt.Attempt.Outcome != Confirmed || receipt.Recovery != want {
			t.Fatalf("advice=%+v, want %q", receipt, want)
		}
	}
	check(UseSessionCode)
	active, _ := service.Snapshot()
	sent := ResolveCommandFailure(err, active)
	now = now.Add(time.Minute)
	check(RequestEmailCode)
	expired, _ := service.Snapshot()
	if got := sent.FollowUp(expired); got != ResolveCommandFailure(err, expired) || got.Recovery != RequestEmailCode {
		t.Fatalf("stale session advice: %+v", got)
	}
	if err := service.VerifyEmailCodeForDelivery(t.Context(), challenge.DeliveryRevision, "expired"); !errors.Is(err, errEmailCodeRejected) || remoteOutcome(err) != NotSubmitted {
		t.Fatalf("expired session delivery submitted: %v", err)
	}
	challenge.ID = "replaced"
	challenge.DeliveryRevision++
	challenge.ExpiresAt += 120
	_, updateErr := store.Update(t.Context(), func(record Record) (Record, error) {
		record.Registration = &RegistrationStep{Challenge: challenge}
		return record, nil
	})
	if updateErr != nil {
		t.Fatal(updateErr)
	}
	if reloadErr := service.ReloadSelection(t.Context()); reloadErr != nil {
		t.Fatal(reloadErr)
	}
	replaced, _ := service.Snapshot()
	late := ResolveCommandFailure(err, replaced)
	if late != sent.FollowUp(replaced) || late.Recovery != "" || late.Feedback == FeedbackRetired ||
		late.Attempt != sent.Attempt || late.Failure != sent.Failure {
		t.Fatalf("replacement must withdraw only the old advice: %+v", late)
	}
}
