package account

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/connectivity/proxyroute"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/serviceauthority"
)

func TestNicknameCancellationPreservesSubmissionOutcome(t *testing.T) {
	other := canceledProxyRequest(t)
	for _, tc := range []struct {
		name     string
		method   string
		cause    error
		outcome  RemoteOutcome
		recovery RecoveryAction
	}{
		{"waiting for CONNECT", http.MethodConnect, nil, NotSubmitted, ""},
		{"unrelated invalid reply", http.MethodConnect, serviceauthority.ErrFormat, NotSubmitted, ""},
		{"unrelated account switch", http.MethodConnect, ErrSuperseded, NotSubmitted, ""},
		{"submitted", http.MethodPost, nil, Unconfirmed, CheckChange},
		{"another request never sent", http.MethodPost, other, Unconfirmed, CheckChange},
		{"another proxy rejected", http.MethodPost, proxyroute.Rejection(http.StatusProxyAuthRequired), Unconfirmed, CheckChange},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config, issued := accountFixture(t)
			stream, err := diagnostics.NewStream(16, nil)
			if err != nil {
				t.Fatal(err)
			}
			config.Diagnostics = stream.Sink()
			config.Store = &MemoryStore{record: cachedRecord(issued)}
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			release := make(chan struct{})
			defer close(release)
			server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != tc.method {
					t.Errorf("unexpected request: %s", r.Method)
				}
				cancel(tc.cause)
				<-release
			}))
			client := server.Client()
			config.Client = client
			if tc.method == http.MethodConnect {
				client.Transport = proxyroute.NewTransport(client.Transport.(*http.Transport).Clone(), time.Second)
				defer client.CloseIdleConnections()
				config.Client = clientFunc(func(req *http.Request) (*http.Response, error) {
					return client.Do(proxyroute.Bind(req, &url.URL{Scheme: "http", Host: "proxy.example:8080"}))
				})
			}
			service := testService(t, config)
			before, _ := service.Snapshot()
			err = service.SetNickname(ctx, before.Account, "New")
			after, _ := service.Snapshot()
			receipt := ResolveCommandFailure(err, after)
			if !errors.Is(err, context.Canceled) || receipt.Failure != (Failure{Code: FailureCanceled}) {
				t.Fatalf("cancellation reported as %s (%s): %v", receipt.Code, receipt.ConnectionIssue, err)
			}
			if receipt.Attempt.Outcome != tc.outcome || receipt.Recovery != tc.recovery || after.ProfileReview.Nickname != (tc.outcome == Unconfirmed) {
				t.Fatalf("outcome=%s recovery=%s review=%v", receipt.Attempt.Outcome, receipt.Recovery, after.ProfileReview)
			}
			service.Close()
			var result diagnostics.Value
			for _, event := range drainDiagnostics(stream) {
				if event.Name() == "account_command_completed" {
					result = event.Payload()
				}
			}
			if result.Get("state").Text() != "canceled" || result.Get("remote_outcome").Text() != string(tc.outcome) || result.Get("connection_issue").Present() {
				t.Fatalf("incorrect cancellation diagnostic: %s", result.Text())
			}
		})
	}
}

func TestRedirectCancellationCannotUndoFirstSubmission(t *testing.T) {
	config, issued := accountFixture(t)
	config.Store = &MemoryStore{record: cachedRecord(issued)}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	release := make(chan struct{})
	defer close(release)
	server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			http.Redirect(w, r, "https://second.example/profile", http.StatusTemporaryRedirect)
		case http.MethodConnect:
			cancel()
			<-release
		default:
			t.Errorf("unexpected request: %s", r.Method)
		}
	}))
	// An injected client can follow a redirect through a proxy even though
	// the built-in client refuses redirects.
	client := server.Client()
	client.Transport = proxyroute.NewTransport(client.Transport.(*http.Transport).Clone(), time.Second)
	defer client.CloseIdleConnections()
	client.CheckRedirect = func(req *http.Request, _ []*http.Request) error {
		*req = *proxyroute.Bind(req, &url.URL{Scheme: "http", Host: "proxy.example:8080"})
		return nil
	}
	config.Client = client
	service := testService(t, config)
	before, _ := service.Snapshot()
	err := service.SetNickname(ctx, before.Account, "New")
	after, _ := service.Snapshot()
	receipt := ResolveCommandFailure(err, after)
	if receipt.Code != FailureCanceled || receipt.Attempt.Outcome != Unconfirmed || receipt.Recovery != CheckChange || !after.ProfileReview.Nickname {
		t.Fatalf("code=%s outcome=%s recovery=%s review=%v", receipt.Code, receipt.Attempt.Outcome, receipt.Recovery, after.ProfileReview)
	}
}

func TestAccountCancellationDuringDial(t *testing.T) {
	for _, route := range []string{"direct", "socks5"} {
		t.Run(route, func(t *testing.T) {
			config, _ := accountFixture(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			transport := proxyroute.NewTransport(&http.Transport{
				DialContext: func(context.Context, string, string) (net.Conn, error) {
					cancel()
					return nil, context.Canceled
				},
			}, time.Second)
			defer transport.CloseIdleConnections()
			client := &http.Client{Transport: transport}
			config.Client = clientFunc(func(req *http.Request) (*http.Response, error) {
				if route == "socks5" {
					req = proxyroute.Bind(req, &url.URL{Scheme: route, Host: "proxy.example:1080"})
				}
				return client.Do(req)
			})
			err := testService(t, config).call(ctx, registrationPath, "", nil, nil)
			if issue := DescribeFailure(err); issue.Code != FailureCanceled || remoteOutcome(err) != NotSubmitted {
				t.Fatalf("dial cancellation: %+v outcome=%s", issue, remoteOutcome(err))
			}
		})
	}
}

func TestUntracedCancellationKeepsSubmissionUnconfirmed(t *testing.T) {
	config, _ := accountFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	config.Client = clientFunc(func(req *http.Request) (*http.Response, error) {
		cancel()
		return nil, req.Context().Err()
	})
	err := testService(t, config).call(ctx, registrationPath, "", nil, nil)
	if issue := DescribeFailure(err); issue.Code != FailureCanceled || remoteOutcome(err) != Unconfirmed {
		t.Fatalf("missing trace treated as evidence: %+v outcome=%s", issue, remoteOutcome(err))
	}
}

func TestProxyDialCancellationDoesNotCancelActiveAccountRequest(t *testing.T) {
	config, _ := accountFixture(t)
	transport := proxyroute.NewTransport(&http.Transport{
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			return nil, context.Canceled
		},
	}, time.Second)
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport}
	config.Client = clientFunc(func(req *http.Request) (*http.Response, error) {
		return client.Do(proxyroute.Bind(req, &url.URL{Scheme: "http", Host: "proxy.example:8080"}))
	})
	err := testService(t, config).call(t.Context(), registrationPath, "", nil, nil)
	if issue := DescribeFailure(err); issue.Code != FailureUnreachable || issue.ConnectionIssue != ConnectionProxy || remoteOutcome(err) != NotSubmitted {
		t.Fatalf("proxy dial misreported: %+v outcome=%s", issue, remoteOutcome(err))
	}
}

func canceledProxyRequest(t *testing.T) error {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	release := make(chan struct{})
	defer close(release)
	proxy := httptest.NewTestServer(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		cancel()
		<-release
	}))
	client := proxy.Client()
	client.Transport = proxyroute.NewTransport(client.Transport.(*http.Transport).Clone(), time.Second)
	defer client.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://other.example", nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.Do(proxyroute.Bind(req, &url.URL{Scheme: "http", Host: "proxy.example:8080"}))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected canceled proxy request, got %v", err)
	}
	return err
}

func TestResponseReadCancellationCannotImportAnotherAccountChange(t *testing.T) {
	config, _ := accountFixture(t)
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	config.Client = clientFunc(func(req *http.Request) (*http.Response, error) {
		cancel(ErrSuperseded)
		return &http.Response{Body: io.NopCloser(iotest.ErrReader(context.Cause(req.Context())))}, nil
	})
	err := testService(t, config).call(ctx, registrationPath, "", nil, nil)
	if failure := DescribeFailure(err); failure != (Failure{Code: FailureCanceled}) || remoteOutcome(err) != Unconfirmed {
		t.Fatalf("unexpected reply failure: %+v, outcome=%s", failure, remoteOutcome(err))
	}
}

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
