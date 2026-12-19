package account

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
)

func TestRegistrationIntentAcrossSharedStore(t *testing.T) {
	for _, response := range []string{"delivery", "sending", "automatic available", "late success", "late application"} {
		t.Run(response, func(t *testing.T) {
			cfg, issued := accountFixture(t)
			ctx := t.Context()
			store := FileStore{Path: filepath.Join(t.TempDir(), "account.json")}
			cfg.Store = store
			start := registrationWithEmailPrompt(cfg, issued)
			start.Issuer = base64.RawURLEncoding.EncodeToString(cfg.Root[:])
			if _, err := store.Update(ctx, func(Record) (Record, error) { return start, nil }); err != nil {
				t.Fatal(err)
			}
			delivery := registrationWithCode(cfg, issued).registrationChallenge()
			cfg.Client = clientFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path != registrationEmailPath {
					t.Fatal("unexpected delivery route")
				}
				return accountReply(t, http.StatusOK, delivery), nil
			})
			cli := testService(t, cfg)
			requests := 0
			cfg.Client = clientFunc(func(req *http.Request) (*http.Response, error) {
				requests++
				var input registrationRequest
				if req.URL.Path != registrationPath || json.NewDecoder(req.Body).Decode(&input) != nil || input.Secret != start.SetupSecret {
					t.Fatal("expected the original setup")
				}
				if requests == 2 {
					if input.Intent != "verify" || input.Challenge != delivery.ID || input.Solution != "code" {
						t.Fatal("did not verify the saved delivery")
					}
					return accountReply(t, http.StatusOK, issued), nil
				}
				expected := inspectRegistration
				if response == "late application" {
					expected = applyRegistration
				}
				if requests != 1 || input.Intent != expected || input.Challenge != "" || input.Solution != "" {
					t.Fatal("unexpected registration intent or answer")
				}
				// The other command commits between the desktop's read and reply.
				if _, err := cli.RequestEmail(ctx, "alice@qq.com"); err != nil {
					t.Fatal(err)
				}
				switch response {
				case "delivery":
					return accountReply(t, http.StatusPreconditionRequired, fault{Kind: "verification", Challenge: delivery}), nil
				case "sending":
					return accountReply(t, http.StatusConflict, fault{Kind: "registration_sending"}), nil
				case "automatic available":
					return accountReply(t, http.StatusPreconditionRequired, fault{Kind: "registration_available"}), nil
				default:
					return accountReply(t, http.StatusOK, issued), nil
				}
			})
			desktop := testService(t, cfg)
			var outcome RefreshOutcome
			var err error
			if response == "late application" {
				err = desktop.Register(ctx)
			} else {
				outcome, err = desktop.RefreshOnce(ctx)
			}
			if response == "delivery" || response == "sending" {
				if err != nil || outcome != RefreshNeedsEmailCode {
					t.Fatal(outcome, err)
				}
			} else if !errors.Is(err, errSetupChanged) {
				t.Fatalf("expected a superseded response, got %v", err)
			}
			saved, err := store.Load(ctx)
			snap, _ := desktop.Snapshot()
			if err != nil || saved.Credential != nil || saved.registrationChallenge() != delivery || snap.Recovery != EnterEmailCode || requests != 1 {
				t.Fatalf("lost concurrent delivery: recovery=%s requests=%d err=%v", snap.Recovery, requests, err)
			}
			if err := desktop.VerifyEmailCodeForDelivery(ctx, delivery.DeliveryRevision, "code"); err != nil || requests != 2 {
				t.Fatal(requests, err)
			}
		})
	}
}

func TestInspectionDoesNotTurnIntoAnApplicationAfterRestart(t *testing.T) {
	cfg, issued := accountFixture(t)
	cfg.Store = &MemoryStore{record: registrationWithEmailPrompt(cfg, issued)}
	calls := 0
	cfg.Client = clientFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		var input registrationRequest
		if req.URL.Path != registrationPath || json.NewDecoder(req.Body).Decode(&input) != nil || input.Secret != issued.Secret {
			t.Fatal("unexpected admission request")
		}
		if calls == 1 && input.Intent == "inspect" {
			return accountReply(t, http.StatusPreconditionRequired, fault{Kind: "registration_available"}), nil
		}
		if calls != 2 || input.Intent != "apply" {
			t.Fatal("missing explicit application")
		}
		return accountReply(t, http.StatusOK, issued), nil
	})
	ctx := t.Context()
	s := testService(t, cfg)
	if outcome, err := s.RefreshOnce(ctx); err != nil || outcome != RefreshNeedsRegistration {
		t.Fatal(outcome, err)
	}
	s.Close()
	next := testService(t, cfg)
	saved, err := cfg.Store.Load(ctx)
	snap, _ := next.Snapshot()
	if err != nil || saved.allowsBackgroundRefresh() || snap.State != RegistrationRequired || saved.Credential != nil || calls != 1 {
		t.Fatalf("inspection allowed an automatic retry: %s %v", snap.State, err)
	}
	if err := next.Register(ctx); err != nil || calls != 2 {
		t.Fatal(calls, err)
	}
}

func TestShareAppliesOnceThenReusesCredential(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg, issued := accountFixture(t)
		var calls atomic.Int32
		cfg.Client = clientFunc(func(req *http.Request) (*http.Response, error) {
			var input registrationRequest
			if calls.Add(1) != 1 || req.URL.Path != registrationPath || json.NewDecoder(req.Body).Decode(&input) != nil ||
				input.Secret == "" || input.Intent != "apply" || input.Challenge != "" || input.Solution != "" {
				t.Errorf("unexpected request %s", req.URL.Path)
			}
			issued.Secret = input.Secret
			return accountReply(t, http.StatusOK, issued), nil
		})
		for range 2 {
			s := testService(t, cfg)
			share := s.NewShareAuthorization(t.Context())
			share.Source("https://node.example")
			synctest.Wait()
			snap, _ := s.Snapshot()
			if snap.State != Ready || calls.Load() != 1 {
				t.Fatalf("share state=%s requests=%d", snap.State, calls.Load())
			}
			share.Close()
			s.Close()
		}
	})
}

func TestPendingSendKeepsSolvedWorkForRetry(t *testing.T) {
	cfg, issued := accountFixture(t)
	work := Challenge{Mode: workChallenge, ID: "work", Bits: 4, ExpiresAt: uint64(cfg.Now().Add(authorityChallengeLifetime).Unix())}
	cfg.Store = &MemoryStore{record: Record{SetupSecret: issued.Secret, Registration: &RegistrationStep{Challenge: work}}}
	var first registrationRequest
	cfg.Client = clientFunc(func(req *http.Request) (*http.Response, error) {
		var input registrationRequest
		if json.NewDecoder(req.Body).Decode(&input) != nil || input.Intent != "verify" || input.Challenge != work.ID || input.Solution == "" {
			t.Fatal("missing work answer")
		}
		if first.Solution == "" {
			first = input
			return accountReply(t, http.StatusConflict, fault{Kind: "registration_sending"}), nil
		}
		if input != first {
			t.Fatal("changed answer on retry")
		}
		return accountReply(t, http.StatusOK, issued), nil
	})
	s := testService(t, cfg)
	ctx := t.Context()
	if err := s.Register(ctx); !errors.Is(err, errSetupChanged) {
		t.Fatal(err)
	}
	saved, err := cfg.Store.Load(ctx)
	if err != nil || saved.registrationChallenge() != work || saved.Registration.WorkSolution != first.Solution {
		t.Fatal("lost completed work", err)
	}
	if err := s.Register(ctx); err != nil {
		t.Fatal(err)
	}
	if snap, _ := s.Snapshot(); snap.State != Ready {
		t.Fatal(snap.State)
	}
}
