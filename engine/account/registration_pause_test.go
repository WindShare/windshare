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
