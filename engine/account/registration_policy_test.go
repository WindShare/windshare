package account

import (
	"encoding/json"
	"net/http"
	"testing"
)

func TestEmailPolicyChangeOnlyRetiresUndeliveredPrompts(t *testing.T) {
	for _, delivered := range []bool{false, true} {
		cfg, issued := accountFixture(t)
		ctx := t.Context()
		start := registrationWithCode(cfg, issued)
		if !delivered {
			start.Proof.Challenge.ID = ""
			start.Proof.Challenge.DeliveryRevision = 0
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
						r.Proof = &Proof{Challenge: newer}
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
