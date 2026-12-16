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
	store := &toggleWriteStore{Store: &MemoryStore{record: Record{SetupSecret: issued.Secret, Proof: &Proof{Challenge: original}}}, full: true}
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

func TestUnsavedDeliveryRetiresPriorCodeAndRequiresResend(t *testing.T) {
	for _, profile := range []bool{false, true} {
		name := "registration"
		if profile {
			name = "profile"
		}
		t.Run(name, func(t *testing.T) {
			config, issued := accountFixture(t)
			old := Challenge{ID: "old", Mode: emailChallenge, DeliveryRevision: 1, ExpiresAt: uint64(config.Now().Unix()) + 120}
			unsaved := old
			unsaved.ID = "unsaved"
			unsaved.DeliveryRevision = 2
			fresh := old
			fresh.ID = "fresh"
			fresh.DeliveryRevision = 3
			const target = "new@example.test"
			original := Record{Issuer: base64.RawURLEncoding.EncodeToString(config.Root[:]), SetupSecret: issued.Secret, Proof: &Proof{Challenge: old}}
			if profile {
				original = cachedRecord(issued)
				original.PendingEmail = PendingEmail{Address: "old@example.test", Challenge: old}
			}
			store := &toggleWriteStore{Store: &MemoryStore{record: original}, full: true}
			config.Store = store
			calls := 0
			config.Client = clientFunc(func(request *http.Request) (*http.Response, error) {
				calls++
				delivery := unsaved
				if calls > 1 {
					delivery = fresh
				}
				switch request.URL.Path {
				case "/v1/accounts/email":
					return accountReply(t, http.StatusOK, delivery), nil
				case "/v1/accounts/profile/email":
					return accountReply(t, http.StatusOK, PendingEmail{Address: target, Challenge: delivery}), nil
				}
				var input struct{ Challenge string }
				if err := json.NewDecoder(request.Body).Decode(&input); err != nil || input.Challenge != fresh.ID {
					t.Fatalf("submitted stale challenge: %v", err)
				}
				if profile {
					return accountReply(t, http.StatusOK, Profile{Revision: 2, Email: target}), nil
				}
				return accountReply(t, http.StatusOK, issued), nil
			})
			s := testService(t, config)
			before, _ := s.Snapshot()
			requestEmail := func() error {
				if profile {
					return s.RequestProfileEmail(t.Context(), before.Account, target)
				}
				_, err := s.RequestEmail(t.Context(), target)
				return err
			}
			err := requestEmail()
			if !errors.Is(err, syscall.ENOSPC) {
				t.Fatal(err)
			}
			if err := s.ReloadSelection(t.Context()); err != nil {
				t.Fatal(err)
			}
			pending, _ := s.Snapshot()
			if pending.EmailCodePending || pending.PendingEmail != (PendingEmail{}) {
				t.Fatal("unsaved or superseded delivery remained active")
			}
			if !profile && (pending.State != EmailRequired || pending.Recovery != RequestEmailCode) {
				t.Fatalf("lost email step after failed save: state=%s recovery=%s", pending.State, pending.Recovery)
			}
			if receipt := ResolveCommandFailure(err, pending); receipt.Recovery != RequestEmailCode || receipt.Attempt.Outcome != Confirmed {
				t.Fatalf("lost delivery receipt: %+v", receipt)
			}
			verify := func(challengeID string) error {
				if profile {
					return s.ConfirmProfileEmail(t.Context(), before.Account, challengeID, "ok")
				}
				return s.VerifyLatestEmailCode(t.Context(), "ok")
			}
			if err := verify(unsaved.ID); err == nil || calls != 1 || remoteOutcome(err) != NotSubmitted {
				t.Fatalf("submitted an unsaved code: %v, calls=%d", err, calls)
			}
			if err := verify(old.ID); err == nil || calls != 1 || remoteOutcome(err) != NotSubmitted {
				t.Fatalf("resurrected a superseded code: %v, calls=%d", err, calls)
			}
			store.full = false
			if err := requestEmail(); err != nil {
				t.Fatalf("resend after storage recovery: %v", err)
			}
			if err := verify(fresh.ID); err != nil || calls != 3 {
				t.Fatalf("verification failed: %v, requests=%d", err, calls)
			}
			after, _ := testService(t, config).Snapshot()
			if after.EmailCodePending || after.PendingEmail.Address != "" || after.Account == "" || profile && after.Profile.Email != target {
				t.Fatal("obsolete challenge survived verification")
			}
		})
	}
}

func TestDeliveryAdviceUpdatesAcrossExpiryAndReplacement(t *testing.T) {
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
	active, _ := service.Snapshot()
	sent := ResolveCommandFailure(err, active)
	if sent.Attempt.Outcome != Confirmed || sent.Recovery != RequestEmailCode || active.EmailCodePending {
		t.Fatalf("unsaved delivery should request a new code: %+v", sent)
	}
	now = now.Add(time.Minute)
	expired, _ := service.Snapshot()
	if got := ResolveCommandFailure(err, expired); got != sent.FollowUp(expired) || got.Recovery != RequestEmailCode {
		t.Fatalf("expired unsaved delivery changed advice: %+v", got)
	}
	challenge.ID = "replaced"
	challenge.DeliveryRevision++
	challenge.ExpiresAt += 120
	_, updateErr := store.Update(t.Context(), func(record Record) (Record, error) { record.Proof = &Proof{Challenge: challenge}; return record, nil })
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
