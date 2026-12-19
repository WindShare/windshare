package account

import (
	"context"
	"encoding/base64"
	"net/http"
	"testing"
	"time"
)

func TestVerificationFeedbackOrder(t *testing.T) {
	for _, tc := range []struct {
		name   string
		op     Operation
		code   FailureCode
		action RecoveryAction
	}{
		{"mistyped", CommandVerify, FailureEmailCodeIncorrect, EnterEmailCode},
		{"exhausted", CommandVerify, FailureEmailCodeRejected, RequestEmailCode},
		{"unconfirmed", CommandVerify, FailureUnreachable, CheckRegistration},
		{"lookup", CommandResume, FailureUnreachable, CheckRegistration},
		{"resend", CommandEmail, FailureUnreachable, CheckDelivery},
		{"resend timed out at authority", CommandEmail, FailureEmailDeliveryTimeout, EnterEmailCode},
		{"resend rejected by authority", CommandEmail, FailureEmailDeliveryUnavailable, EnterEmailCode},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config, issued := accountFixture(t)
			ctx := t.Context()
			original := registrationWithCode(config, issued)
			original.Issuer = base64.RawURLEncoding.EncodeToString(config.Root[:])
			first := original.registrationChallenge()
			second := first
			second.ID, second.DeliveryRevision = "replacement", first.DeliveryRevision+1
			store := &selectionCountingStore{Store: &MemoryStore{record: original}}
			config.Store = store
			calls := 0
			config.Client = clientFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				if tc.code == FailureUnreachable {
					return nil, context.DeadlineExceeded
				}
				if tc.code == FailureEmailDeliveryUnavailable {
					return accountReply(t, http.StatusServiceUnavailable, fault{Kind: "email_delivery_unavailable"}), nil
				}
				if tc.code == FailureEmailDeliveryTimeout {
					return accountReply(t, http.StatusGatewayTimeout, fault{Kind: "email_delivery_timeout"}), nil
				}
				prompt := first
				if tc.code == FailureEmailCodeRejected {
					prompt = Challenge{Mode: emailChallenge, ExpiresAt: first.ExpiresAt}
				}
				return accountReply(t, http.StatusPreconditionRequired, fault{Kind: "verification", Challenge: prompt}), nil
			})
			s := testService(t, config)
			var err error
			if tc.op == CommandEmail {
				_, err = s.RequestEmail(ctx, "first@example.test")
			} else {
				err = s.VerifyEmailCodeForDelivery(ctx, first.DeliveryRevision, "input")
				if tc.op == CommandResume {
					err = s.ResumeRegistration(ctx)
				}
			}
			before, _ := s.Snapshot()
			start := ResolveCommandFailure(err, before)
			if start.Attempt.Operation != tc.op || start.Code != tc.code || start.Recovery != tc.action {
				t.Fatalf("original: %+v", start)
			}

			config.Client = clientFunc(func(*http.Request) (*http.Response, error) {
				return accountReply(t, http.StatusOK, second), nil
			})
			other := testService(t, config)
			if _, err := other.RequestEmail(ctx, "next@example.test"); err != nil {
				t.Fatal(err)
			}
			if err := s.ReloadSelection(ctx); err != nil {
				t.Fatal(err)
			}
			after, _ := s.Snapshot()
			if after.registrationCodeID != second.ID || after.Recovery != EnterEmailCode {
				t.Fatal("replacement not active")
			}
			reads, writes, requests := store.reads, store.updates, calls
			early, late := start.FollowUp(after), ResolveCommandFailure(err, after)
			if early != late || late.Recovery != "" || late.Feedback != FeedbackRetired ||
				late.Attempt != start.Attempt || late.Failure != start.Failure || late.FollowUp(before) != late {
				t.Fatalf("stale feedback: early=%+v late=%+v", early, late)
			}
			if store.reads != reads || store.updates != writes || requests != calls {
				t.Fatal("feedback performed I/O")
			}

			// A coalesced read can miss the entire lifetime of the replacement.
			if _, err := store.Update(ctx, func(r Record) (Record, error) {
				return retireVerification(r).apply(r), nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := s.ReloadSelection(ctx); err != nil {
				t.Fatal(err)
			}
			retired, _ := s.Snapshot()
			if retired.EmailCodePending || ResolveCommandFailure(err, retired) != late || start.FollowUp(retired) != late {
				t.Fatal("a retired replacement revived an older verification")
			}
		})
	}
}

func TestVerificationFeedbackWhileRequestPending(t *testing.T) {
	cfg, issued := accountFixture(t)
	original := registrationWithCode(cfg, issued)
	cfg.Store = &MemoryStore{record: original}
	ctx := t.Context()
	var s *Service
	calls := 0
	cfg.Client = clientFunc(func(*http.Request) (*http.Response, error) {
		calls++
		if _, err := cfg.Store.Update(ctx, func(r Record) (Record, error) {
			r.Registration.Challenge.ID = "other"
			r.Registration.Challenge.DeliveryRevision++
			return r, nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := s.ReloadSelection(ctx); err != nil {
			t.Fatal(err)
		}
		return nil, context.DeadlineExceeded
	})
	s = testService(t, cfg)
	err := s.VerifyLatestEmailCode(ctx, "input")
	current, _ := s.Snapshot()
	receipt := ResolveCommandFailure(err, current)
	if calls != 1 || current.Recovery != EnterEmailCode || receipt.Attempt.Outcome != Unconfirmed || receipt.Recovery != "" || receipt.Feedback != FeedbackRetired {
		t.Fatalf("obsolete lookup: %+v calls=%d", receipt, calls)
	}
}

func TestPendingIssuanceSurvivesDeliveryExpiry(t *testing.T) {
	cfg, issued := accountFixture(t)
	now := cfg.Now()
	cfg.Now = func() time.Time { return now }
	cfg.Store = &MemoryStore{record: registrationWithCode(cfg, issued)}
	cfg.Client = clientFunc(func(*http.Request) (*http.Response, error) { return nil, context.DeadlineExceeded })
	s := testService(t, cfg)
	err := s.VerifyLatestEmailCode(t.Context(), "input")
	before, _ := s.Snapshot()
	pending := ResolveCommandFailure(err, before)
	now = now.Add(authorityChallengeLifetime)
	expired, _ := s.Snapshot()
	if expired.EmailCodePending || expired.Recovery != CheckRegistration || pending.FollowUp(expired) != pending || ResolveCommandFailure(err, expired) != pending {
		t.Fatal("expiration alone cannot resolve an unknown issuance")
	}
}

func TestRefusedDeliveryRequiresLiveCode(t *testing.T) {
	for _, failure := range []struct {
		kind        string
		status      int
		withoutCode RecoveryAction
	}{
		{"email_delivery_timeout", http.StatusGatewayTimeout, RequestEmailCode},
		{"email_recipient_rejected", http.StatusBadRequest, RequestEmailCode},
		{"email_delivery_unavailable", http.StatusServiceUnavailable, RetryLater},
		{"registration_unavailable", http.StatusServiceUnavailable, RetryLater},
	} {
		t.Run(failure.kind, func(t *testing.T) {
			for _, resend := range []bool{false, true} {
				cfg, issued := accountFixture(t)
				now := cfg.Now()
				cfg.Now = func() time.Time { return now }
				initial := Record{SetupSecret: issued.Secret}
				if resend {
					initial = registrationWithCode(cfg, issued)
				}
				cfg.Store = &MemoryStore{record: initial}
				cfg.Client = clientFunc(func(*http.Request) (*http.Response, error) {
					return accountReply(t, failure.status, fault{Kind: failure.kind}), nil
				})
				s := testService(t, cfg)
				_, err := s.RequestEmail(t.Context(), "target@example.test")
				start, _ := s.Snapshot()
				receipt := ResolveCommandFailure(err, start)
				if resend && receipt.Recovery != EnterEmailCode || !resend && receipt.Recovery != failure.withoutCode {
					t.Fatalf("unexpected initial advice (resend=%t): %+v", resend, receipt)
				}
				now = now.Add(authorityChallengeLifetime)
				expired, _ := s.Snapshot()
				if failure.kind == "registration_unavailable" {
					assertRegistrationPaused(t, s)
				}
				followup := receipt.FollowUp(expired)
				if followup.Recovery != failure.withoutCode || followup != ResolveCommandFailure(err, expired) {
					t.Fatalf("refusal without a live code (resend=%t): %+v", resend, followup)
				}
			}
		})
	}
}

func TestUnconfirmedOperationsBeforeFirstDelivery(t *testing.T) {
	cfg, issued := accountFixture(t)
	cfg.Store = &MemoryStore{record: Record{SetupSecret: issued.Secret}}
	cfg.Client = clientFunc(func(*http.Request) (*http.Response, error) { return nil, context.DeadlineExceeded })
	s := testService(t, cfg)
	check := func(err error, want RecoveryAction) {
		t.Helper()
		current, _ := s.Snapshot()
		receipt := ResolveCommandFailure(err, current)
		if receipt.Recovery != want || receipt.Feedback == FeedbackRetired || receipt.FollowUp(current) != receipt {
			t.Fatalf("lost advice for %s: got %q, want %q", receipt.Attempt.Operation, receipt.Recovery, want)
		}
	}
	ctx := t.Context()
	check(s.VerifyLatestEmailCode(ctx, "input"), RequestEmailCode)
	_, err := s.RequestEmail(ctx, "first@example.test")
	check(err, CheckDelivery)
	check(s.ResumeRegistration(ctx), CheckRegistration)
}

func TestReplacedProfileCodeCannotInheritMistake(t *testing.T) {
	cfg, issued := accountFixture(t)
	original := cachedRecord(issued)
	original.PendingEmail = profileDelivery(cfg, "first", 1)
	cfg.Store = &MemoryStore{record: original}
	cfg.Client = clientFunc(func(*http.Request) (*http.Response, error) {
		return accountReply(t, http.StatusBadRequest, fault{Kind: "email_code_incorrect"}), nil
	})
	s := testService(t, cfg)
	ctx := t.Context()
	before, _ := s.Snapshot()
	err := s.ConfirmProfileEmail(ctx, before.Account, "first", "input")
	start := ResolveCommandFailure(err, before)
	if start.Recovery != EnterEmailCode || start.Code != FailureEmailCodeIncorrect {
		t.Fatalf("lost retry: %+v", start)
	}
	if _, err := cfg.Store.Update(ctx, func(r Record) (Record, error) {
		r.PendingEmail = profileDelivery(cfg, "second", 2)
		return r, nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.ReloadSelection(ctx); err != nil {
		t.Fatal(err)
	}
	after, _ := s.Snapshot()
	late := ResolveCommandFailure(err, after)
	if late != start.FollowUp(after) || late.Feedback != FeedbackRetired || late.Recovery != "" || after.PendingEmail.Challenge.ID != "second" {
		t.Fatalf("replacement inherited an old mistake: %+v", late)
	}
}
