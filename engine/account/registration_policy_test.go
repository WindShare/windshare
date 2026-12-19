package account

import (
	"context"
	"encoding/json"
	"net/http"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func registrationWithEmailPrompt(cfg Config, issued session) Record {
	return Record{SetupSecret: issued.Secret, Registration: &RegistrationStep{Challenge: Challenge{
		Mode: emailChallenge, ExpiresAt: uint64(cfg.Now().Add(authorityChallengeLifetime).Unix()),
	}}}
}

func TestRetryRechecksEmailPromptBeforeExpiry(t *testing.T) {
	for _, action := range []Operation{CommandRegister, CommandRefresh} {
		t.Run(string(action), func(t *testing.T) {
			cfg, issued := accountFixture(t)
			start := registrationWithEmailPrompt(cfg, issued)
			cfg.Store = &MemoryStore{record: start}
			work := Challenge{Mode: workChallenge, ID: "new-work", Bits: 4, ExpiresAt: start.registrationChallenge().ExpiresAt}
			calls := 0
			cfg.Client = clientFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				var input struct {
					Secret              string `json:"client_secret"`
					Challenge, Solution string
				}
				if req.URL.Path != registrationPath || json.NewDecoder(req.Body).Decode(&input) != nil ||
					input.Secret != start.SetupSecret || input.Challenge != "" || input.Solution != "" {
					t.Fatal("expected fresh admission for the original setup")
				}
				if action == CommandRefresh {
					return accountReply(t, http.StatusPreconditionRequired, fault{Kind: "verification", Challenge: work}), nil
				}
				return accountReply(t, http.StatusOK, issued), nil
			})
			s := testService(t, cfg)
			ctx := t.Context()
			if action == CommandRefresh {
				outcome, err := s.RefreshOnce(ctx)
				if err != nil || outcome != RefreshNeedsRegistration {
					t.Fatalf("refresh returned %s, %v", outcome, err)
				}
				saved, err := cfg.Store.Load(ctx)
				if err != nil || saved.registrationChallenge() != work || saved.Registration.WorkSolution != "" {
					t.Fatal("refresh must save the new work without solving it")
				}
			} else {
				if err := s.Register(ctx); err != nil {
					t.Fatal(err)
				}
				if current, _ := s.Snapshot(); current.State != Ready {
					t.Fatalf("automatic registration still blocked: %s", current.State)
				}
			}
			if calls != 1 {
				t.Fatalf("admission requests = %d, want 1", calls)
			}
		})
	}
}

func TestShareKeepsEmailPromptUntilExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg, issued := accountFixture(t)
		base, start := cfg.Now(), time.Now()
		cfg.Now = func() time.Time { return base.Add(time.Since(start)) }
		cfg.Store = &MemoryStore{record: registrationWithEmailPrompt(cfg, issued)}
		var attempts atomic.Int32
		cfg.Client = clientFunc(func(req *http.Request) (*http.Response, error) {
			attempts.Add(1)
			if req.URL.Path != registrationPath {
				t.Errorf("unexpected request %s", req.URL.Path)
			}
			return accountReply(t, http.StatusServiceUnavailable, fault{Kind: "registration_unavailable"}), nil
		})
		s := testService(t, cfg)
		share := s.NewShareAuthorization(t.Context())
		defer share.Close()
		share.Source("https://node.example")
		synctest.Wait()
		time.Sleep(authorityChallengeLifetime - time.Second)
		synctest.Wait()
		current, _ := s.Snapshot()
		if calls := attempts.Load(); calls != 0 || current.Recovery != RequestEmailCode {
			t.Fatalf("background rechecked a live prompt: calls=%d recovery=%s", calls, current.Recovery)
		}
		time.Sleep(time.Second + RefreshInterval)
		synctest.Wait()
		current, _ = s.Snapshot()
		if calls := attempts.Load(); calls != 1 || current.State != RegistrationPaused {
			t.Fatalf("expired prompt: calls=%d state=%s", calls, current.State)
		}
	})
}

func TestPromptRetryPreservesConcurrentDelivery(t *testing.T) {
	for _, action := range []string{"first check", "refresh", "register", "verify", "resend"} {
		t.Run(action, func(t *testing.T) {
			cfg, issued := accountFixture(t)
			ctx := t.Context()
			initial := registrationWithEmailPrompt(cfg, issued)
			switch action {
			case "first check":
				initial = Record{SetupSecret: issued.Secret}
			case "verify", "resend":
				initial = registrationWithCode(cfg, issued)
			}
			cfg.Store = &MemoryStore{record: initial}
			delivery := registrationWithCode(cfg, issued).registrationChallenge()
			delivery.ID = "replacement"
			delivery.DeliveryRevision++
			cfg.Client = clientFunc(func(req *http.Request) (*http.Response, error) {
				if _, err := cfg.Store.Update(ctx, func(current Record) (Record, error) {
					current.Registration = &RegistrationStep{Challenge: delivery}
					return current, nil
				}); err != nil {
					t.Fatal(err)
				}
				return accountReply(t, http.StatusServiceUnavailable, fault{Kind: "registration_unavailable"}), nil
			})
			s := testService(t, cfg)
			var err error
			switch action {
			case "first check", "refresh":
				_, err = s.RefreshOnce(ctx)
			case "register":
				err = s.Register(ctx)
			case "verify":
				err = s.VerifyLatestEmailCode(ctx, "expired")
			case "resend":
				_, err = s.RequestEmail(ctx, "member@example.test")
			}
			current, _ := s.Snapshot()
			if err == nil || current.Recovery != EnterEmailCode || current.RegistrationCodeRevision != delivery.DeliveryRevision {
				t.Fatalf("late pause displaced the new delivery: err=%v recovery=%s", err, current.Recovery)
			}
			receipt := ResolveCommandFailure(err, current)
			if receipt.Feedback != FeedbackRetired || receipt.Recovery != "" || receipt.Code != FailureRegistrationUnavailable {
				t.Fatalf("late pause advice: %+v", receipt)
			}
		})
	}
}

func TestPauseFeedbackEndsWhenPolicyRecovers(t *testing.T) {
	cfg, issued := accountFixture(t)
	ctx := t.Context()
	initial := registrationWithEmailPrompt(cfg, issued)
	cfg.Store = &MemoryStore{record: initial}
	available := false
	cfg.Client = clientFunc(func(req *http.Request) (*http.Response, error) {
		if !available {
			return accountReply(t, http.StatusServiceUnavailable, fault{Kind: "registration_unavailable"}), nil
		}
		return accountReply(t, http.StatusPreconditionRequired, fault{Kind: "verification", Challenge: initial.registrationChallenge()}), nil
	})
	s := testService(t, cfg)
	_, err := s.RefreshOnce(ctx)
	current, _ := s.Snapshot()
	receipt := ResolveCommandFailure(err, current)
	if receipt.Recovery != RetryLater {
		t.Fatal(receipt.Recovery)
	}
	available = true
	if outcome, err := s.RefreshOnce(ctx); err != nil || outcome != RefreshNeedsEmail {
		t.Fatal(outcome, err)
	}
	current, _ = s.Snapshot()
	if next := receipt.FollowUp(current); next.Feedback != FeedbackRetired || next.Recovery != "" || next != ResolveCommandFailure(err, current) {
		t.Fatalf("obsolete pause survived policy recovery: %+v", next)
	}
}

func TestPromptRetryChecksLostRegistrationResponse(t *testing.T) {
	cfg, issued := accountFixture(t)
	start := registrationWithEmailPrompt(cfg, issued)
	cfg.Store = &MemoryStore{record: start}
	calls := 0
	cfg.Client = clientFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		if calls == 1 && req.URL.Path == registrationPath {
			return nil, context.DeadlineExceeded
		}
		requireTicketRequest(t, req, start.SetupSecret)
		return accountReply(t, http.StatusOK, issued), nil
	})
	s := testService(t, cfg)
	err := s.Register(t.Context())
	if current, _ := s.Snapshot(); err != nil || current.State != Ready || calls != 2 {
		t.Fatalf("lost registration reply: err=%v state=%s calls=%d", err, current.State, calls)
	}
}

func TestEmailPolicyChangeOnlyRetiresUndeliveredPrompts(t *testing.T) {
	for _, delivered := range []bool{false, true} {
		cfg, issued := accountFixture(t)
		ctx := t.Context()
		start := registrationWithEmailPrompt(cfg, issued)
		if delivered {
			start = registrationWithCode(cfg, issued)
		}
		cfg.Store = &MemoryStore{record: start}
		calls := 0
		cfg.Client = clientFunc(func(req *http.Request) (*http.Response, error) {
			calls++
			if calls == 1 && req.URL.Path == registrationEmailPath {
				return accountReply(t, http.StatusForbidden, fault{Kind: "denied", Reason: "email_registration_disabled"}), nil
			}
			var input struct{ Challenge, Solution string }
			if calls != 2 || req.URL.Path != registrationPath || json.NewDecoder(req.Body).Decode(&input) != nil ||
				input.Challenge != start.registrationChallenge().ID || (input.Solution == "code") != delivered {
				t.Fatal("wrong step after registration policy change")
			}
			return accountReply(t, http.StatusOK, issued), nil
		})
		s := testService(t, cfg)
		_, err := s.RequestEmail(ctx, "new@example.test")
		current, _ := s.Snapshot()
		receipt := ResolveCommandFailure(err, current)
		if calls != 1 || receipt.Code != FailureEmailRegistrationDisabled || current.EmailCodePending != delivered {
			t.Fatalf("delivered=%t receipt=%+v", delivered, receipt)
		}
		if delivered {
			if err := s.VerifyLatestEmailCode(ctx, "code"); receipt.Recovery != EnterEmailCode || err != nil {
				t.Fatalf("lost original delivery: %s, %v", receipt.Recovery, err)
			}
		} else if err := s.Register(ctx); receipt.Recovery != RestartRegistration || err != nil {
			t.Fatalf("could not register immediately: %s, %v", receipt.Recovery, err)
		}
		if calls != 2 {
			t.Fatalf("stale prompt blocked registration: %d requests", calls)
		}
	}
}

func TestObsoleteRegistrationAnswerRequiresANewRequest(t *testing.T) {
	for _, concurrent := range []bool{false, true} {
		cfg, issued := accountFixture(t)
		ctx := t.Context()
		start := registrationWithCode(cfg, issued)
		original := start.registrationChallenge()
		newer := original
		newer.ID = "newer"
		newer.DeliveryRevision++
		cfg.Store = &MemoryStore{record: start}
		calls := 0
		cfg.Client = clientFunc(func(req *http.Request) (*http.Response, error) {
			calls++
			var input struct {
				Secret              string `json:"client_secret"`
				Challenge, Solution string
			}
			if req.URL.Path != "/v1/accounts" || json.NewDecoder(req.Body).Decode(&input) != nil || input.Secret != start.SetupSecret {
				t.Fatal("unexpected registration request")
			}
			if calls == 1 {
				if input.Challenge != original.ID || input.Solution != "code" {
					t.Fatal("missing submitted answer")
				}
				if concurrent {
					if _, err := cfg.Store.Update(ctx, func(r Record) (Record, error) {
						r.Registration = &RegistrationStep{Challenge: newer}
						return r, nil
					}); err != nil {
						t.Fatal(err)
					}
				}
				return accountReply(t, http.StatusConflict, fault{Kind: "registration_changed"}), nil
			}
			if calls != 2 || input.Challenge != "" || input.Solution != "" || concurrent {
				t.Fatal("replayed a retired answer")
			}
			return accountReply(t, http.StatusOK, issued), nil
		})
		s := testService(t, cfg)
		err := s.VerifyLatestEmailCode(ctx, "code")
		current, _ := s.Snapshot()
		receipt := ResolveCommandFailure(err, current)
		if calls != 1 || receipt.Attempt.Outcome != Rejected || receipt.Code != FailureSetupChanged {
			t.Fatalf("unexpected verification receipt: %+v, requests=%d", receipt, calls)
		}
		saved, err := cfg.Store.Load(ctx)
		if err != nil || saved.Credential != nil {
			t.Fatalf("verification issued a device: %v", err)
		}
		if concurrent {
			if saved.registrationChallenge() != newer || receipt.Recovery != EnterEmailCode {
				t.Fatalf("lost the concurrent delivery: %+v", receipt)
			}
			continue
		}
		if saved.registrationChallenge().IsDelivery() || saved.RetiredDeliveryRevision != original.DeliveryRevision ||
			current.State != RegistrationRequired || receipt.Recovery != RestartRegistration {
			t.Fatalf("stale challenge still active: state=%s receipt=%+v", current.State, receipt)
		}
		s.Close()
		s = testService(t, cfg)
		restarted, _ := s.Snapshot()
		if saved.allowsBackgroundRefresh() || restarted.State != RegistrationRequired {
			t.Fatal("a passive share could silently create a different account after restart")
		}
		if err := s.Register(ctx); err != nil || calls != 2 {
			t.Fatalf("fresh registration: %v, requests=%d", err, calls)
		}
	}
}
