package account

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/core/serviceauthority"
)

func TestPausedRegistrationRequiresExplicitApplication(t *testing.T) {
	for _, action := range []string{"refresh", "resend", "verify", "first email"} {
		t.Run(action, func(t *testing.T) {
			cfg, issued := accountFixture(t)
			ctx := t.Context()
			cfg.Store = FileStore{Path: filepath.Join(t.TempDir(), "account.json")}
			delivery := registrationWithCode(cfg, issued).registrationChallenge()
			now := cfg.Now()
			cfg.Now = func() time.Time { return now }
			paused := false
			var intents []registrationIntent
			cfg.Client = clientFunc(func(req *http.Request) (*http.Response, error) {
				switch req.URL.Path {
				case registrationEmailPath:
					if !paused {
						return accountReply(t, http.StatusOK, delivery), nil
					}
				case registrationPath:
					var input registrationRequest
					if err := json.NewDecoder(req.Body).Decode(&input); err != nil {
						t.Fatal(err)
					}
					if !paused {
						intents = append(intents, input.Intent)
						if input.Intent == inspectRegistration {
							return accountReply(t, http.StatusPreconditionRequired, fault{Kind: "registration_available"}), nil
						}
						issued.Secret = input.Secret
						return accountReply(t, http.StatusOK, issued), nil
					}
				default:
					t.Fatal(req.URL.Path)
				}
				return accountReply(t, http.StatusServiceUnavailable, fault{Kind: "registration_unavailable"}), nil
			})
			s := testService(t, cfg)
			if action != "first email" {
				if _, err := s.RequestEmail(ctx, "member@example.test"); err != nil {
					t.Fatal(err)
				}
			}
			paused = true
			if action != "verify" {
				now = time.Unix(int64(delivery.ExpiresAt), 0)
			}
			var err error
			switch action {
			case "refresh":
				_, err = s.RefreshOnce(ctx)
			case "verify":
				err = s.VerifyLatestEmailCode(ctx, "expired")
			default:
				_, err = s.RequestEmail(ctx, "member@example.test")
			}
			if DescribeFailure(err).Code != FailureRegistrationUnavailable {
				t.Fatal(err)
			}
			assertRegistrationPaused(t, s)
			s.Close()
			paused = false
			next := testService(t, cfg)
			if outcome, err := next.RefreshOnce(ctx); err != nil || outcome != RefreshNeedsRegistration {
				t.Fatalf("refresh=%s err=%v intents=%v", outcome, err, intents)
			}
			record, err := cfg.Store.Load(ctx)
			if err != nil || record.Credential != nil || record.allowsBackgroundRefresh() ||
				action != "first email" && record.RetiredDeliveryRevision != delivery.DeliveryRevision {
				t.Fatalf("inspection changed ownership or lost retirement: %v", err)
			}
			if err := next.Register(ctx); err != nil || len(intents) != 2 || intents[0] != inspectRegistration || intents[1] != applyRegistration {
				t.Fatalf("explicit registration: err=%v intents=%v", err, intents)
			}
		})
	}
}

func TestNewShareRechecksPausedRegistrationWithoutApplying(t *testing.T) {
	for _, path := range []string{"same process", "restart"} {
		t.Run(path, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cfg, issued := accountFixture(t)
				expired := registrationWithCode(cfg, issued)
				expired.Registration.Challenge.ExpiresAt = uint64(cfg.Now().Unix())
				cfg.Store = &MemoryStore{record: expired}
				calls := 0
				cfg.Client = clientFunc(func(req *http.Request) (*http.Response, error) {
					var input registrationRequest
					if req.URL.Path != registrationPath || json.NewDecoder(req.Body).Decode(&input) != nil ||
						input.Intent != inspectRegistration || input.Secret != issued.Secret {
						t.Errorf("unexpected request %s intent=%s", req.URL.Path, input.Intent)
					}
					calls++
					if calls == 1 {
						return accountReply(t, http.StatusServiceUnavailable, fault{Kind: "registration_unavailable"}), nil
					}
					return accountReply(t, http.StatusPreconditionRequired, fault{Kind: "registration_available"}), nil
				})
				s := testService(t, cfg)
				if _, err := s.RefreshOnce(t.Context()); DescribeFailure(err).Code != FailureRegistrationUnavailable {
					t.Fatal(err)
				}
				if path == "restart" {
					s.Close()
					s = testService(t, cfg)
				}
				share := s.NewShareAuthorization(t.Context())
				defer share.Close()
				source := share.Source("https://node.example")
				source.InvalidateAnonymous()
				synctest.Wait()
				auth := source.ReserveRegistrationAuthorization()
				if calls != 2 || auth.State != serviceauthority.AdmissionUserActionRequired || auth.Cause != nil {
					t.Fatalf("calls=%d admission=%s cause=%v", calls, auth.State.Name(), auth.Cause)
				}
			})
		})
	}
}
