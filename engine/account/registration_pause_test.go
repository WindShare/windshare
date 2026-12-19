package account

import (
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/core/serviceauthority"
)

func TestRegistrationPauseWaitsForInitialNodePolicy(t *testing.T) {
	now, key, descriptor := loadNodeDiscoveryFixture(t)
	for _, mode := range []string{"anonymous", "unknown"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				config, issued := accountFixture(t)
				start := time.Now()
				config.Now = func() time.Time { return time.Unix(now, 0).Add(time.Since(start)) }
				config.ResolveNode = func(string) (Node, bool) { return Node{Key: key}, true }
				probe := make(chan struct{})
				var registrations atomic.Int32
				config.Client = clientFunc(func(req *http.Request) (*http.Response, error) {
					switch req.URL.Path {
					case "/.well-known/windshare":
						select {
						case <-probe:
						case <-req.Context().Done():
							return nil, req.Context().Err()
						}
						if mode == "anonymous" {
							return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(string(descriptor)))}, nil
						}
						return accountReply(t, http.StatusNotFound, nil), nil
					case "/v1/accounts":
						registrations.Add(1)
						return accountReply(t, http.StatusServiceUnavailable, fault{Kind: "registration_unavailable"}), nil
					default:
						t.Errorf("unexpected request %s", req.URL.Path)
						return nil, ErrNotConfigured
					}
				})
				service := testService(t, config)
				share := service.NewShareAuthorization(t.Context())
				defer share.Close()
				source := share.Source("https://node.example")
				// A fast authority can answer before the first relay has even acquired a dial slot.
				synctest.Wait()
				assertRegistrationPaused(t, service)
				waiting := source.ReserveRegistrationAuthorization()
				if waiting.State != serviceauthority.AdmissionPendingSetup {
					t.Fatalf("exited before anonymous discovery: %s", waiting.State.Name())
				}
				close(probe)
				synctest.Wait()
				select {
				case <-waiting.Changed:
				default:
					t.Fatal("initial discovery did not wake admission")
				}
				auth := source.ReserveRegistrationAuthorization()
				if mode == "anonymous" {
					if auth.State != serviceauthority.AdmissionReady || !auth.Anonymous {
						t.Fatalf("late anonymous result: %s", auth.State.Name())
					}
					auth.Reservation.Finish(serviceauthority.RegistrationMayHaveBeenSent)
				} else if auth.State != serviceauthority.AdmissionUserActionRequired || DescribeFailure(auth.Cause).Code != FailureRegistrationUnavailable {
					t.Fatalf("blocked route: %s, %v", auth.State.Name(), auth.Cause)
				}

				closeView := service.ObserveAccount()
				time.Sleep(10 * MaximumRetry)
				closeView()
				synctest.Wait()
				assertRegistrationPaused(t, service)
				if got := registrations.Load(); got != 1 {
					t.Fatalf("paused setup made %d submissions", got)
				}
				// The CLI can install a credential while the desktop waits with its selection intact.
				if _, err := config.Store.Update(t.Context(), func(Record) (Record, error) {
					return cachedRecord(issued), nil
				}); err != nil {
					t.Fatal(err)
				}
				time.Sleep(PollInterval)
				synctest.Wait()
				if current, _ := service.Snapshot(); current.State != Ready {
					t.Fatalf("external login left account %s", current.State)
				}
				if mode == "unknown" {
					requireBearer(t, source, issued.Ticket)
				}
			})
		})
	}
}

func assertRegistrationPaused(t *testing.T, service *Service) {
	t.Helper()
	current, _ := service.Snapshot()
	if current.State != RegistrationPaused || current.Failure.Code != FailureRegistrationUnavailable ||
		current.Recovery != RetryLater || !current.RetryAt.IsZero() {
		t.Fatalf("state=%s issue=%s recovery=%s retry=%v", current.State, current.Failure.Code, current.Recovery, current.RetryAt)
	}
}

func TestRegistrationPauseWhileRequestingEmail(t *testing.T) {
	for _, step := range []string{"address", "expired", "live", "concurrent"} {
		t.Run(step, func(t *testing.T) {
			cfg, issued := accountFixture(t)
			ctx := t.Context()
			initial := registrationWithEmailPrompt(cfg, issued)
			delivered := registrationWithCode(cfg, issued)
			if step == "live" || step == "expired" {
				initial = delivered
				if step == "expired" {
					initial.Registration.Challenge.ExpiresAt = uint64(cfg.Now().Unix())
				}
			}
			cfg.Store = &MemoryStore{record: initial}
			calls := 0
			cfg.Client = clientFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				if calls == 2 && req.URL.Path == registrationPath {
					checkSubmittedChallenge(t, req, delivered.registrationChallenge())
					return accountReply(t, http.StatusOK, issued), nil
				}
				if calls != 1 || req.URL.Path != registrationEmailPath {
					t.Fatalf("unexpected request %d to %s", calls, req.URL.Path)
				}
				if step == "concurrent" {
					if _, err := cfg.Store.Update(ctx, func(current Record) (Record, error) {
						current.Registration = delivered.Registration
						return current, nil
					}); err != nil {
						t.Fatal(err)
					}
				}
				return accountReply(t, http.StatusServiceUnavailable, fault{Kind: "registration_unavailable"}), nil
			})
			s := testService(t, cfg)
			_, err := s.RequestEmail(ctx, "another@example.test")
			snap, _ := s.Snapshot()
			receipt := ResolveCommandFailure(err, snap)
			if calls != 1 || receipt.Code != FailureRegistrationUnavailable || receipt.Attempt != (Attempt{CommandEmail, Rejected}) {
				t.Fatalf("requests=%d receipt=%+v", calls, receipt)
			}
			switch step {
			case "address", "expired":
				assertRegistrationPaused(t, s)
				if receipt.Recovery != RetryLater || snap.EmailCodePending {
					t.Fatalf("paused delivery: %+v", receipt)
				}
				return
			case "concurrent":
				if receipt.Feedback != FeedbackRetired {
					t.Fatalf("late refusal applied to newer delivery: %+v", receipt)
				}
			case "live":
				if receipt.Recovery != EnterEmailCode {
					t.Fatalf("lost previous code: %+v", receipt)
				}
			}
			if snap.State != EmailRequired || snap.Recovery != EnterEmailCode {
				t.Fatalf("cannot verify: state=%s recovery=%s", snap.State, snap.Recovery)
			}
			if err := s.VerifyEmailCodeForDelivery(ctx, snap.RegistrationCodeRevision, "code"); err != nil || calls != 2 {
				t.Fatalf("verification=%v requests=%d", err, calls)
			}
		})
	}
}

func TestCachedVerificationPreservesMailPause(t *testing.T) {
	for _, action := range []string{"refresh", "register", "typo"} {
		t.Run(action, func(t *testing.T) {
			cfg, issued := accountFixture(t)
			ctx := t.Context()
			initial := registrationWithCode(cfg, issued)
			cfg.Store = &MemoryStore{record: Record{SetupSecret: issued.Secret}}
			now := cfg.Now()
			cfg.Now = func() time.Time { return now }
			delivery := initial.registrationChallenge()
			newer := delivery
			newer.ID = "replacement"
			newer.DeliveryRevision++
			newer.ExpiresAt += uint64(authorityChallengeLifetime / time.Second)
			first := true
			cfg.Client = clientFunc(func(req *http.Request) (*http.Response, error) {
				switch {
				case req.URL.Path == registrationEmailPath && first:
					first = false
					return accountReply(t, http.StatusOK, delivery), nil
				case req.URL.Path == registrationEmailPath && delivery.HasEmailCode(now):
					return accountReply(t, http.StatusServiceUnavailable, fault{Kind: "registration_unavailable"}), nil
				case req.URL.Path == registrationEmailPath:
					return accountReply(t, http.StatusOK, newer), nil
				case req.URL.Path == registrationPath && action == "typo":
					return accountReply(t, http.StatusPreconditionRequired, fault{Kind: "verification", Challenge: delivery}), nil
				default:
					t.Fatalf("unexpected recheck: %s", req.URL.Path)
					return nil, nil
				}
			})
			s := testService(t, cfg)
			if _, err := s.RequestEmail(ctx, "member@example.test"); err != nil {
				t.Fatal(err)
			}
			_, err := s.RequestEmail(ctx, "member@example.test")
			if DescribeFailure(err).Code != FailureRegistrationUnavailable {
				t.Fatal(err)
			}
			before, _ := s.Snapshot()
			receipt := ResolveCommandFailure(err, before)
			switch action {
			case "refresh":
				if outcome, err := s.RefreshOnce(ctx); err != nil || outcome != RefreshNeedsEmailCode {
					t.Fatal(outcome, err)
				}
			case "register":
				if err := s.Register(ctx); err != nil {
					t.Fatal(err)
				}
			case "typo":
				if err := s.VerifyLatestEmailCode(ctx, "typo"); DescribeFailure(err).Code != FailureEmailCodeIncorrect {
					t.Fatal(err)
				}
			}
			if snap, _ := s.Snapshot(); snap.Recovery != EnterEmailCode {
				t.Fatal(snap.Recovery)
			}
			now = time.Unix(int64(delivery.ExpiresAt), 0)
			assertRegistrationPaused(t, s)
			if _, err := s.RequestEmail(ctx, "member@example.test"); err != nil {
				t.Fatal(err)
			}
			after, _ := s.Snapshot()
			if next := receipt.FollowUp(after); next.Feedback != FeedbackRetired || next != ResolveCommandFailure(err, after) {
				t.Fatalf("old refusal affected replacement: %+v", next)
			}
			now = time.Unix(int64(newer.ExpiresAt), 0)
			if snap, _ := s.Snapshot(); snap.Recovery != RequestEmailCode {
				t.Fatalf("successful delivery kept an old pause: %s", snap.Recovery)
			}
		})
	}
}

func TestShareRequiresCodeUntilPausedDeliveryExpires(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg, issued := accountFixture(t)
		base, start := cfg.Now(), time.Now()
		cfg.Now = func() time.Time { return base.Add(time.Since(start)) }
		initial := registrationWithCode(cfg, issued)
		cfg.Store = &MemoryStore{record: initial}
		cfg.Client = clientFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path != registrationEmailPath {
				t.Errorf("unexpected request during pause: %s", req.URL.Path)
			}
			return accountReply(t, http.StatusServiceUnavailable, fault{Kind: "registration_unavailable"}), nil
		})
		s := testService(t, cfg)
		if _, err := s.RequestEmail(t.Context(), "second@example.test"); DescribeFailure(err).Code != FailureRegistrationUnavailable {
			t.Fatal(err)
		}
		share := s.NewShareAuthorization(t.Context())
		defer share.Close()
		source := share.Source("https://node.example")
		source.InvalidateAnonymous()
		synctest.Wait()
		if auth := source.ReserveRegistrationAuthorization(); auth.State != serviceauthority.AdmissionUserActionRequired || auth.Cause != nil {
			t.Fatalf("expected code entry: %s, %v", auth.State.Name(), auth.Cause)
		}
		expires := time.Unix(int64(initial.registrationChallenge().ExpiresAt), 0)
		time.Sleep(expires.Sub(cfg.Now()))
		synctest.Wait()
		assertRegistrationPaused(t, s)
		if auth := source.ReserveRegistrationAuthorization(); DescribeFailure(auth.Cause).Code != FailureRegistrationUnavailable {
			t.Fatalf("expired code still offered: %s, %v", auth.State.Name(), auth.Cause)
		}
	})
}

func TestAutomaticRegistrationRetriesOrdinaryServiceOutage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		config, _ := accountFixture(t)
		base, start := config.Now(), time.Now()
		config.Now = func() time.Time { return base.Add(time.Since(start)) }
		var attempts atomic.Int32
		config.Client = clientFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path != "/v1/accounts" {
				t.Errorf("unexpected request %s", req.URL.Path)
			}
			if attempts.Add(1) == 1 {
				return accountReply(t, http.StatusServiceUnavailable, nil), nil
			}
			return accountReply(t, http.StatusServiceUnavailable, fault{Kind: "registration_unavailable"}), nil
		})
		service := testService(t, config)
		share := service.NewShareAuthorization(t.Context())
		defer share.Close()
		share.Source("https://node.example")
		synctest.Wait()
		current, _ := service.Snapshot()
		if current.State != Unavailable || current.Recovery != WaitForRetry || current.RetryAt.IsZero() {
			t.Fatalf("ordinary outage: state=%s recovery=%s retry=%v", current.State, current.Recovery, current.RetryAt)
		}
		time.Sleep(current.RetryAt.Sub(config.Now()))
		synctest.Wait()
		assertRegistrationPaused(t, service)
		time.Sleep(2 * MaximumRetry)
		synctest.Wait()
		if attempts.Load() != 2 {
			t.Fatalf("registration attempts = %d, want one retry", attempts.Load())
		}
	})
}

func TestRegistrationPauseRechecksOnUserIntent(t *testing.T) {
	for _, retry := range []string{"register", "refresh", "new share"} {
		t.Run(retry, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				config, _ := accountFixture(t)
				var attempts atomic.Int32
				config.Client = clientFunc(func(req *http.Request) (*http.Response, error) {
					if req.URL.Path != "/v1/accounts" {
						t.Errorf("unexpected request %s", req.URL.Path)
					}
					if attempts.Add(1) == 1 {
						return accountReply(t, http.StatusServiceUnavailable, fault{Kind: "registration_unavailable"}), nil
					}
					return accountReply(t, http.StatusPreconditionRequired, fault{Kind: "verification",
						Challenge: Challenge{Mode: emailChallenge, ExpiresAt: uint64(config.Now().Add(time.Minute).Unix())}}), nil
				})
				service := testService(t, config)
				share := service.NewShareAuthorization(t.Context())
				defer share.Close()
				share.Source("https://node.example")
				synctest.Wait()
				share.Source("https://second.example")
				synctest.Wait()
				assertRegistrationPaused(t, service)
				var err error
				switch retry {
				case "register":
					err = service.Register(t.Context())
				case "refresh":
					_, err = service.RefreshOnce(t.Context())
				case "new share":
					next := service.NewShareAuthorization(t.Context())
					defer next.Close()
					next.Source("https://node.example")
				}
				synctest.Wait()
				current, _ := service.Snapshot()
				if err != nil || current.State != EmailRequired || attempts.Load() != 2 {
					t.Fatalf("retry=%v state=%s attempts=%d", err, current.State, attempts.Load())
				}
			})
		})
	}
}
