package account

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"syscall"
	"testing"
)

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

func TestAccountEditRedialFailure(t *testing.T) {
	for _, tc := range []struct {
		op    Operation
		err   error
		issue ConnectionIssue
	}{
		{CommandNickname, &net.DNSError{}, ConnectionDNS},
		{CommandNickname, &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}, ConnectionRefused},
		{CommandPassword, &net.DNSError{}, ConnectionDNS},
	} {
		t.Run(string(tc.op)+"/"+string(tc.issue), func(t *testing.T) {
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
			warm, err := client.Get(cfg.URL)
			if err != nil {
				t.Fatal(err)
			}
			warm.Body.Close()
			conn.stale.Store(true)

			service := testService(t, cfg)
			before, _ := service.Snapshot()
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
