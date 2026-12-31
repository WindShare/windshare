package account

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/connectivity/proxyroute"
)

// Use net/http's connection trace so a simulated dial failure carries
// the same submission evidence as a real one.
func failAccountDial(req *http.Request, cause error) (*http.Response, error) {
	tr := &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) {
		return nil, cause
	}}
	return tr.RoundTrip(req)
}

func TestNicknameTimeoutBeforeAndAfterSubmission(t *testing.T) {
	for _, tc := range []struct {
		delivered    bool
		dials, edits int32
		budget       time.Duration
		outcome      RemoteOutcome
		recovery     RecoveryAction
	}{
		{false, 1, 0, RequestTimeout, NotSubmitted, ""},
		{true, 2, 1, RequestTimeout + outcomeCheckTimeout, Unconfirmed, CheckChange},
	} {
		synctest.Test(t, func(t *testing.T) {
			cfg, issued := accountFixture(t)
			cfg.URL = "http://127.0.0.1"
			cfg.Store = &MemoryStore{record: cachedRecord(issued)}
			release := make(chan struct{})
			defer close(release)
			var dials, edits atomic.Int32
			server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v1/accounts/profile/nickname" {
					edits.Add(1)
				}
				<-release
			}))
			tr := server.Client().Transport.(*http.Transport)
			dial := tr.DialContext
			tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
				dials.Add(1)
				if !tc.delivered {
					<-release
					return nil, context.DeadlineExceeded
				}
				return dial(ctx, network, addr)
			}
			cfg.Client = newAuthorityClient(tr)
			service := testService(t, cfg)
			before, _ := service.Snapshot()
			start := time.Now()
			err := service.SetNickname(t.Context(), before.Account, "Wind")
			after, _ := service.Snapshot()
			receipt := ResolveCommandFailure(err, after)
			if dials.Load() != tc.dials || edits.Load() != tc.edits || time.Since(start) != tc.budget ||
				receipt.Attempt.Outcome != tc.outcome || receipt.ConnectionIssue != ConnectionTimeout ||
				receipt.Recovery != tc.recovery || after.ProfileReview.Nickname != tc.delivered {
				t.Fatalf("delivered=%t dials=%d edits=%d elapsed=%s outcome=%s issue=%s recovery=%q review=%v",
					tc.delivered, dials.Load(), edits.Load(), time.Since(start), receipt.Attempt.Outcome,
					receipt.ConnectionIssue, receipt.Recovery, after.ProfileReview)
			}
		})
	}
}

func TestInvalidProxyBeforeConnectionAcquisition(t *testing.T) {
	cfg, _ := accountFixture(t)
	selector := proxyroute.Selector(func(key string) string {
		if key == "HTTPS_PROXY" {
			return "http://invalid:99999"
		}
		return ""
	})
	cfg.Client = newAuthorityClient(roundTripFunc(func(req *http.Request) (*http.Response, error) {
		_, err := proxyroute.Select(selector, req)
		return nil, err
	}))
	err := testService(t, cfg).call(t.Context(), registrationPath, "", nil, nil)
	if got := DescribeFailure(err); got.ConnectionIssue != ConnectionProxyConfig || remoteOutcome(err) != NotSubmitted {
		t.Fatalf("invalid proxy: %+v outcome=%s", got, remoteOutcome(err))
	}
}

// Fail at the socket, after net/http may have buffered the entire POST.
// Closing the idle connection instead would race the pool's read loop.
type staleAccountConn struct {
	net.Conn
	stale, failed atomic.Bool
}

func (c *staleAccountConn) Write(p []byte) (int, error) {
	if c.stale.Load() {
		c.failed.Store(true)
		return 0, errors.New("idle connection expired")
	}
	return c.Conn.Write(p)
}

func (c *staleAccountConn) expireAfterWarmup(t *testing.T, client *authorityClient, url string) {
	t.Helper()
	warm, err := client.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	warm.Body.Close()
	c.stale.Store(true)
}

func TestAccountEditCONNECTTimeoutAfterStaleTunnel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg, issued := accountFixture(t)
		cfg.Store = &MemoryStore{record: cachedRecord(issued)}
		release := make(chan struct{})
		defer close(release)
		var connects atomic.Int32
		var proxy *httptest.Server
		proxy = httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodConnect {
				t.Errorf("unexpected request: %s", r.Method)
				return
			}
			if connects.Add(1) > 1 {
				<-release
				return
			}
			conn, _, err := http.NewResponseController(w).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			defer conn.Close()
			_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\n\r\n")
			target := tls.Server(conn, proxy.TLS)
			reader := bufio.NewReader(target)
			if req, err := http.ReadRequest(reader); err != nil || req.Method != http.MethodGet {
				t.Errorf("expected warmup request: %v", err)
				return
			}
			_, _ = io.WriteString(target, "HTTP/1.1 204 No Content\r\n\r\n")
			if _, err := http.ReadRequest(reader); err == nil {
				t.Error("edit reached the target over a stale tunnel")
			}
		}))
		base := proxy.Client().Transport.(*http.Transport).Clone()
		dial := base.DialContext
		var first staleAccountConn
		base.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			raw, err := dial(ctx, network, addr)
			if err != nil || first.stale.Load() {
				return raw, err
			}
			first.Conn = raw
			return &first, nil
		}
		tr := proxyroute.NewTransport(base, 2*RequestTimeout)
		defer tr.CloseIdleConnections()
		client := newAuthorityClient(throughProxy(tr, "http"))
		first.expireAfterWarmup(t, client, cfg.URL)
		cfg.Client = client
		service := testService(t, cfg)
		before, _ := service.Snapshot()
		err := service.SetNickname(t.Context(), before.Account, "Wind")
		after, _ := service.Snapshot()
		receipt := ResolveCommandFailure(err, after)
		if !first.failed.Load() || connects.Load() != 2 || receipt.ConnectionIssue != ConnectionProxy ||
			receipt.Attempt.Outcome != NotSubmitted || after.ProfileReview.Nickname {
			t.Fatalf("stale write=%v CONNECTs=%d issue=%s outcome=%s review=%v",
				first.failed.Load(), connects.Load(), receipt.ConnectionIssue, receipt.Attempt.Outcome, after.ProfileReview)
		}
	})
}

func TestAccountEditRedialFailure(t *testing.T) {
	for _, tc := range []struct {
		name  string
		op    Operation
		err   error
		issue ConnectionIssue
	}{
		{"dns", CommandNickname, &net.DNSError{}, ConnectionDNS},
		{"refused", CommandNickname, &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}, ConnectionRefused},
		{"dns", CommandPassword, &net.DNSError{}, ConnectionDNS},
		{"network unreachable", CommandPassword, &net.OpError{Op: "dial", Err: syscall.ENETUNREACH}, ""},
	} {
		t.Run(string(tc.op)+"/"+tc.name, func(t *testing.T) {
			cfg, issued := accountFixture(t)
			cfg.Store = &MemoryStore{record: cachedRecord(issued)}
			cfg.URL = "http://127.0.0.1"
			server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					t.Errorf("unexpected request: %s", r.URL.Path)
				}
				w.WriteHeader(http.StatusNoContent)
			}))
			transport := server.Client().Transport.(*http.Transport)
			dial := transport.DialContext
			var dials atomic.Int32
			var conn staleAccountConn
			transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
				if dials.Add(1) != 1 {
					return nil, tc.err
				}
				raw, err := dial(ctx, network, addr)
				if err != nil {
					return nil, err
				}
				conn.Conn = raw
				return &conn, nil
			}
			client := newAuthorityClient(transport)
			cfg.Client = client
			conn.expireAfterWarmup(t, client, cfg.URL)

			service := testService(t, cfg)
			before, _ := service.Snapshot()
			var err error
			if tc.op == CommandNickname {
				err = service.SetNickname(t.Context(), before.Account, "Wind")
			} else {
				err = service.SetPassword(t.Context(), before.Account, "alice", "test-password")
			}
			after, _ := service.Snapshot()
			receipt := ResolveCommandFailure(err, after)
			if !conn.failed.Load() || dials.Load() != 2 || receipt.Code != FailureUnreachable || receipt.ConnectionIssue != tc.issue ||
				receipt.Attempt != (Attempt{tc.op, NotSubmitted}) || receipt.Recovery != "" || after.ProfileReview.Nickname {
				t.Fatalf("stale write=%v dials=%d code=%s issue=%s outcome=%s recovery=%q review=%v",
					conn.failed.Load(), dials.Load(), receipt.Code, receipt.ConnectionIssue, receipt.Attempt.Outcome, receipt.Recovery, after.ProfileReview)
			}
		})
	}
}

func TestUntracedSubmissionBeforeRedirect(t *testing.T) {
	for _, code := range []FailureCode{FailureCanceled, FailureUnreachable} {
		t.Run(string(code), func(t *testing.T) {
			cfg, _ := accountFixture(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, "https://second.example/account", http.StatusTemporaryRedirect)
			}))
			second := &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) {
				if code == FailureCanceled {
					cancel()
					return nil, context.Canceled
				}
				return nil, &net.DNSError{}
			}}
			defer second.CloseIdleConnections()
			cfg.Client = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.Response == nil {
					// Only the second transport reports connection events to the caller.
					return server.Client().Transport.RoundTrip(req.WithContext(t.Context()))
				}
				return second.RoundTrip(req)
			})}
			err := testService(t, cfg).call(ctx, registrationPath, "", nil, nil)
			if got := DescribeFailure(err); got.Code != code || remoteOutcome(err) != Unconfirmed {
				t.Fatalf("redirect failure=%+v outcome=%s", got, remoteOutcome(err))
			}
		})
	}
}
