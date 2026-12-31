package account

import (
	"net/http"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/connectivity/proxyroute"
	"github.com/windshare/windshare/core/serviceauthority"
)

func TestAccountProxyRejectionWaitsForIndependentAnonymousPolicy(t *testing.T) {
	_, key, descriptor := loadNodeDiscoveryFixture(t)
	for _, test := range []struct {
		name      string
		anonymous bool
	}{
		{"all blocked", false},
		{"anonymous allowed", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				config, _ := accountFixture(t)
				start, epoch := time.Now(), config.Now()
				config.Now = func() time.Time { return epoch.Add(time.Since(start)) }
				config.ResolveNode = func(string) (Node, bool) { return Node{Key: key}, true }
				release := make(chan struct{})
				recheck := make(chan struct{})
				var requests atomic.Int32
				config.Client = clientFunc(func(req *http.Request) (*http.Response, error) {
					if requests.Add(1) > 2 {
						select {
						case <-recheck:
						case <-req.Context().Done():
							return nil, req.Context().Err()
						}
					}
					if req.URL.Path == "/.well-known/windshare" {
						select {
						case <-release:
							if test.anonymous {
								return accountReply(t, http.StatusOK, descriptor), nil
							}
						case <-req.Context().Done():
							return nil, req.Context().Err()
						}
					}
					return nil, proxyroute.Rejection(http.StatusProxyAuthRequired)
				})
				service := testService(t, config)
				share := service.NewShareAuthorization(t.Context())
				defer share.Close()
				source := share.Source("https://node.example")
				synctest.Wait()
				waiting := source.ReserveRegistrationAuthorization()
				if waiting.State != serviceauthority.AdmissionPendingSetup {
					t.Fatalf("before node policy: %s", waiting.State.Name())
				}
				close(release)
				synctest.Wait()
				select {
				case <-waiting.Changed:
				default:
					t.Fatal("first probe did not wake admission")
				}
				auth := source.ReserveRegistrationAuthorization()
				if test.anonymous {
					if auth.State != serviceauthority.AdmissionReady || !auth.Anonymous || auth.Bearer != "" {
						t.Fatalf("anonymous admission: %s", auth.State.Name())
					}
					auth.Reservation.Finish(serviceauthority.RegistrationMayHaveBeenSent)
				} else if proxy := proxyroute.OnlyFailure(auth.Cause); auth.State != serviceauthority.AdmissionTemporaryFailure || proxy == nil || proxy.Problem != proxyroute.Authentication {
					t.Fatalf("blocked admission: %s cause=%v", auth.State.Name(), auth.Cause)
				}
				// An independent configured relay can keep the share alive.
				time.Sleep(2 * RefreshInterval)
				synctest.Wait()
				if got := requests.Load(); got != 2 {
					t.Fatalf("account or node polled after rejection: %d requests", got)
				}
				if !test.anonymous {
					next := service.NewShareAuthorization(t.Context())
					defer next.Close()
					fresh := next.Source("https://node.example")
					if waiting := fresh.ReserveRegistrationAuthorization(); waiting.State != serviceauthority.AdmissionPendingSetup {
						t.Fatalf("new share inherited stale rejection: %s", waiting.State.Name())
					}
					close(recheck)
					synctest.Wait()
					if got := requests.Load(); got != 4 {
						t.Fatalf("new share did not recheck account and node: %d requests", got)
					}
				}
			})
		})
	}
}

func TestAdmittedAccountRecoversAfterProxyRepair(t *testing.T) {
	for _, problem := range []proxyroute.Problem{proxyroute.Connection, proxyroute.Authentication, proxyroute.Certificate} {
		t.Run(string(problem), func(t *testing.T) {
			testAdmittedAccountProxyRepair(t, problem)
		})
	}
}

func testAdmittedAccountProxyRepair(t *testing.T, problem proxyroute.Problem) {
	synctest.Test(t, func(t *testing.T) {
		config, issued := accountFixture(t)
		start, epoch := time.Now(), config.Now()
		config.Now = func() time.Time { return epoch.Add(time.Since(start)) }
		expired := cachedRecord(issued)
		expired.Ticket = ""
		config.Store = &MemoryStore{record: expired}
		var attempts atomic.Int32
		config.Client = clientFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path != ticketPath {
				t.Errorf("unexpected route %s", req.URL.Path)
			}
			if attempts.Add(1) == 1 {
				return nil, &proxyroute.Failure{Problem: problem}
			}
			return accountReply(t, http.StatusOK, issued), nil
		})
		service := testService(t, config)
		share := service.NewShareAuthorization(t.Context())
		defer share.Close()
		service.mu.Lock()
		share.settleAttributionLocked(attributionAccount)
		service.mu.Unlock()
		source := share.Source("https://node.example")
		synctest.Wait()
		wait := source.ReserveRecoveryAuthorization()
		if f := proxyroute.OnlyFailure(wait.Cause); wait.State != serviceauthority.AdmissionTemporaryFailure || f == nil || f.Problem != problem || f.RequiresAction() != (problem != proxyroute.Connection) {
			t.Fatalf("missing proxy diagnosis: %s cause=%v", wait.State.Name(), wait.Cause)
		}
		time.Sleep(MinimumRetry)
		synctest.Wait()
		if got := source.ReserveRecoveryAuthorization(); got.State != serviceauthority.AdmissionReady || got.Bearer != issued.Ticket {
			t.Fatalf("ticket renewal after proxy repair: %s", got.State.Name())
		}
	})
}
