package account

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/core/serviceauthority"
)

func registrationWithCode(cfg Config, issued session) Record {
	return Record{SetupSecret: issued.Secret, Registration: &RegistrationStep{Challenge: Challenge{
		Mode: emailChallenge, ID: "delivery", DeliveryRevision: 1, ExpiresAt: uint64(cfg.Now().Unix()) + 120,
	}}}
}

func TestBlockedRegistrationChecksOriginalIssuance(t *testing.T) {
	for _, mode := range []string{"resume", "refresh", "verify", "lost reply", "write failed"} {
		t.Run(mode, func(t *testing.T) {
			cfg, issued := accountFixture(t)
			start := registrationWithCode(cfg, issued)
			store := &toggleWriteStore{Store: &MemoryStore{record: start}, full: mode == "write failed"}
			cfg.Store = store
			calls := 0
			cfg.Client = clientFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				if calls == 1 && (mode == "verify" || mode == "lost reply") {
					if req.URL.Path != "/v1/accounts" {
						t.Fatal("missing verification")
					}
					if mode == "lost reply" {
						return nil, context.DeadlineExceeded
					}
				} else {
					requireTicketRequest(t, req, issued.Secret)
				}
				if calls == 1 || (mode == "lost reply" && calls == 2) {
					return accountReply(t, http.StatusForbidden, fault{Kind: "denied", Reason: denialAccountBlocked}), nil
				}
				return accountReply(t, http.StatusOK, issued), nil
			})
			s := testService(t, cfg)
			var err error
			if mode == "verify" || mode == "lost reply" {
				err = s.VerifyLatestEmailCode(t.Context(), "code")
			} else {
				err = s.ResumeRegistration(t.Context())
			}
			status, changed := s.Snapshot()
			receipt := ResolveCommandFailure(err, status)
			if status.State != Denied || status.Failure.Code != FailureAccountBlocked || status.Recovery != CheckRegistration ||
				receipt.Code != FailureAccountBlocked || receipt.Recovery != CheckRegistration {
				t.Fatalf("blocked setup: %s / %s / %s, receipt=%+v", status.State, status.Failure.Code, status.Recovery, receipt)
			}
			if mode == "lost reply" && (receipt.Attempt.Outcome != Unconfirmed || !errors.Is(err, context.DeadlineExceeded)) {
				t.Fatalf("lost original outcome: %+v", receipt)
			}
			if mode == "write failed" {
				if receipt.Storage.Kind == "" {
					t.Fatal("missing storage failure")
				}
				store.full = false
				if err := s.ReloadSelection(t.Context()); err != nil {
					t.Fatal(err)
				}
			} else {
				s = testService(t, cfg)
				status, changed = s.Snapshot()
				if status.State != Denied || status.Recovery != CheckRegistration {
					t.Fatal("lost recovery on restart")
				}
			}
			before := calls
			if mode == "refresh" {
				_, err = s.RefreshOnce(t.Context())
			} else {
				err = s.ResumeRegistration(t.Context())
			}
			after, _ := s.Snapshot()
			saved, loadErr := store.Load(t.Context())
			if err != nil || loadErr != nil || calls != before+1 || after.State != Ready || saved.Denial != "" ||
				saved.Credential == nil || saved.Credential.Secret != start.SetupSecret || saved.Registration != nil {
				t.Fatalf("did not recover original registration: %v, %v, calls=%d state=%s", err, loadErr, calls, after.State)
			}
			select {
			case <-changed:
			default:
				t.Fatal("observer not notified")
			}
		})
	}
}

func TestBlockedUnissuedEmailRequiresFreshVerification(t *testing.T) {
	cfg, issued := accountFixture(t)
	start := registrationWithCode(cfg, issued)
	cfg.Store = &MemoryStore{record: start}
	calls := 0
	cfg.Client = clientFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		switch calls {
		case 1:
			if req.URL.Path != "/v1/accounts" {
				t.Fatal("missing registration")
			}
			return accountReply(t, http.StatusForbidden, fault{Kind: "denied", Reason: denialAccountBlocked}), nil
		case 2:
			requireTicketRequest(t, req, issued.Secret)
			return accountReply(t, http.StatusForbidden, fault{Kind: "denied", Reason: denialCredentials}), nil
		case 3:
			if req.URL.Path != "/v1/accounts/email" {
				t.Fatal("missing explicit delivery")
			}
			next := start.Registration.Challenge
			next.ID, next.DeliveryRevision = "new", 2
			return accountReply(t, http.StatusOK, next), nil
		case 4:
			if req.URL.Path != "/v1/accounts" {
				t.Fatal("missing new verification")
			}
			return accountReply(t, http.StatusOK, issued), nil
		}
		t.Fatalf("unexpected request: %s", req.URL.Path)
		return nil, nil
	})
	s := testService(t, cfg)
	if err := s.VerifyLatestEmailCode(t.Context(), "code"); DescribeFailure(err).Code != FailureAccountBlocked {
		t.Fatal(err)
	}
	err := s.ResumeRegistration(t.Context())
	snap, _ := s.Snapshot()
	if receipt := ResolveCommandFailure(err, snap); receipt.Recovery != RequestEmailCode || snap.Recovery != RequestEmailCode ||
		snap.EmailCodePending || snap.State != Denied || calls != 2 {
		t.Fatalf("unissued registration: %+v state=%s action=%s calls=%d", receipt, snap.State, snap.Recovery, calls)
	}
	s = testService(t, cfg)
	if status, _ := s.Snapshot(); status.Recovery != RequestEmailCode {
		t.Fatal("restart lost email recovery")
	}
	if err := s.VerifyLatestEmailCode(t.Context(), "code"); err == nil || calls != 2 {
		t.Fatal("consumed code submitted again")
	}
	if _, err := s.RequestEmail(t.Context(), "person@example.test"); err != nil {
		t.Fatal(err)
	}
	s = testService(t, cfg)
	if status, _ := s.Snapshot(); status.State != Denied || status.Recovery != EnterEmailCode || status.RegistrationCodeRevision != 2 {
		t.Fatal("new code not available")
	}
	share := s.NewShareAuthorization(t.Context())
	defer share.Close()
	if got := (&Source{share: share, address: "node"}).ReserveRegistrationAuthorization(); got.State != serviceauthority.AdmissionDenied {
		t.Fatal("delivery cleared restriction")
	}
	if err := s.VerifyLatestEmailCode(t.Context(), "new code"); err != nil {
		t.Fatal(err)
	}
	if status, _ := s.Snapshot(); status.State != Ready || calls != 4 {
		t.Fatalf("recovery %s requests=%d", status.State, calls)
	}
}

func TestBlockedSetupKeepsItsRestrictionAcrossUnsuccessfulChecks(t *testing.T) {
	for _, tc := range []struct {
		name  string
		reply func(*testing.T) (*http.Response, error)
		code  FailureCode
	}{
		{"limited", func(t *testing.T) (*http.Response, error) {
			return accountReply(t, http.StatusTooManyRequests, fault{Kind: "rate_limited", RetryAfter: 42}), nil
		}, FailureRateLimited},
		{"timeout", func(*testing.T) (*http.Response, error) { return nil, context.DeadlineExceeded }, FailureUnreachable},
		{"bad reply", func(t *testing.T) (*http.Response, error) {
			return accountReply(t, http.StatusServiceUnavailable, fault{Kind: "denied", Reason: denialCredentialRevoked}), nil
		}, FailureServiceResponse},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, issued := accountFixture(t)
			cfg.Store = &MemoryStore{record: Record{SetupSecret: issued.Secret, Denial: denialAccountBlocked}}
			calls := 0
			cfg.Client = clientFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				requireTicketRequest(t, req, issued.Secret)
				return tc.reply(t)
			})
			s := testService(t, cfg)
			err := s.ResumeRegistration(t.Context())
			after, _ := s.Snapshot()
			receipt := ResolveCommandFailure(err, after)
			if calls != 1 || receipt.Code != tc.code || after.Failure.Code != FailureAccountBlocked || after.Recovery != CheckRegistration {
				t.Fatalf("lost restriction or new outcome: calls=%d receipt=%+v recovery=%s", calls, receipt, after.Recovery)
			}
			if tc.code == FailureRateLimited && (receipt.RetryAfterSeconds != 42 || receipt.Recovery != RetryLater) {
				t.Fatal("lost retry advice")
			}
		})
	}
}

func TestBlockedSetupCheckDoesNotReplaceNewerSelection(t *testing.T) {
	cfg, issued := accountFixture(t)
	replacement := cachedRecord(otherAccount(t, cfg, issued))
	cfg.Store = &MemoryStore{record: Record{SetupSecret: issued.Secret, Denial: denialAccountBlocked}}
	cfg.Client = clientFunc(func(req *http.Request) (*http.Response, error) {
		requireTicketRequest(t, req, issued.Secret)
		if _, err := cfg.Store.Update(t.Context(), func(Record) (Record, error) { return replacement, nil }); err != nil {
			t.Fatal(err)
		}
		return accountReply(t, http.StatusForbidden, fault{Kind: "denied", Reason: denialCredentials}), nil
	})
	s := testService(t, cfg)
	err := s.ResumeRegistration(t.Context())
	status, _ := s.Snapshot()
	if !errors.Is(err, ErrSuperseded) || status.State != Ready || status.Credential != replacement.selectionKey().credential ||
		ResolveCommandFailure(err, status).Recovery != CheckAccount {
		t.Fatalf("newer device lost: %v state=%s", err, status.State)
	}
}

func TestBlockedVerificationCanFinishSavingIssuedCredential(t *testing.T) {
	cfg, issued := accountFixture(t)
	record := registrationWithCode(cfg, issued)
	record.Denial = denialUnissuedEmail
	store := &toggleWriteStore{Store: &MemoryStore{record: record}, full: true}
	cfg.Store = store
	calls := 0
	cfg.Client = clientFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		if calls > 1 {
			requireTicketRequest(t, req, issued.Secret)
		}
		return accountReply(t, http.StatusOK, issued), nil
	})
	s := testService(t, cfg)
	err := s.VerifyLatestEmailCode(t.Context(), "code")
	status, _ := s.Snapshot()
	if remoteOutcome(err) != Confirmed || status.State != Denied || status.Recovery != ResumeRegistration || status.EmailCodePending {
		t.Fatalf("lost confirmed issuance: %v state=%s next=%s", err, status.State, status.Recovery)
	}
	store.full = false
	if err := s.ResumeRegistration(t.Context()); err != nil || calls != 2 {
		t.Fatalf("retry: %v requests=%d", err, calls)
	}
}

func TestRestrictedSetupNeverReplaysRegistrationInBackground(t *testing.T) {
	for _, reason := range []string{denialAccountBlocked, denialCredentialRevoked} {
		t.Run(reason, func(t *testing.T) {
			config, issued := accountFixture(t)
			synctest.Test(t, func(t *testing.T) {
				now, start := config.Now(), time.Now()
				config.Now = func() time.Time { return now.Add(time.Since(start)) }
				config.Store = &MemoryStore{record: Record{SetupSecret: issued.Secret, Denial: reason}}
				config.Client = clientFunc(func(req *http.Request) (*http.Response, error) {
					t.Errorf("unexpected request %s", req.URL.Path)
					return nil, context.Canceled
				})
				s := testService(t, config)
				defer s.ObserveAccount()()
				share := s.NewShareAuthorization(t.Context())
				defer share.Close()
				share.Source("primary")
				time.Sleep(2 * MaximumRetry)
				synctest.Wait()
				if reason == denialCredentialRevoked {
					if err := s.ResumeRegistration(t.Context()); DescribeFailure(err).Code != FailureCredentialRevoked {
						t.Fatal(err)
					}
					if _, err := s.RefreshOnce(t.Context()); DescribeFailure(err).Code != FailureCredentialRevoked {
						t.Fatal(err)
					}
				}
				status, _ := s.Snapshot()
				if status.State != Denied || !status.RetryAt.IsZero() {
					t.Fatal("promised automatic registration")
				}
			})
		})
	}
}
