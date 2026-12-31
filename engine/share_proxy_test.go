package engine

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/windshare/windshare/connectivity/proxyroute"
	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/engine/relayprofile"
)

func TestShareProxyWaitUsesOneFailureCodeAcrossAdmissionAndRegistration(t *testing.T) {
	for _, tc := range []struct {
		problem proxyroute.Problem
		code    FailureCode
	}{
		{proxyroute.Connection, FailureProxyUnavailable},
		{proxyroute.Authentication, FailureProxyAuth},
		{proxyroute.Certificate, FailureProxyCertificate},
	} {
		auth := registrationAuthorizationFailure(relayset.Attempt{
			Authorization: relayset.AuthorizationTemporaryFailure,
			Failure:       &proxyroute.Failure{Problem: tc.problem},
		})
		availability := relayAvailability(relayset.SenderAvailability{Total: 2, ProxyProblem: tc.problem})
		if auth == nil || auth.Code != tc.code || availability.ProxyProblem != tc.code {
			t.Errorf("%s: authorization=%v availability=%+v", tc.problem, auth, availability)
		}
	}
	if got := relayAvailability(relayset.SenderAvailability{Total: 1}); got.ProxyProblem != "" {
		t.Fatalf("ordinary handshake blamed the proxy: %+v", got)
	}
}

func TestExplicitShareProxyFailures(t *testing.T) {
	// The native transport snapshots its environment once per process. Both
	// schemes can share one isolated snapshot without resetting a live pool.
	const child = "WINDSHARE_TEST_EXPLICIT_SHARE_PROXY"
	if os.Getenv(child) != "1" {
		const childTimeout = 15 * time.Second
		ctx, cancel := context.WithTimeout(t.Context(), childTimeout)
		defer cancel()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^"+t.Name()+"$")
		cmd.Env = append(os.Environ(), child+"=1")
		// The parent waits for all child output, so a second race-detector
		// exit delay only adds a second to the short suite.
		if os.Getenv("GORACE") == "" {
			cmd.Env = append(cmd.Env, "GORACE=atexit_sleep_ms=0")
		}
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("isolated share: %v\n%s", err, output)
		}
		return
	}

	var connects atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect || r.Host != "self-hosted.invalid:443" {
			t.Errorf("unexpected proxy request: %s %s", r.Method, r.Host)
		}
		connects.Add(1)
		w.WriteHeader(http.StatusProxyAuthRequired)
	}))
	defer proxy.Close()
	t.Setenv("HTTP_PROXY", "http://user:proxy-secret@proxy.invalid:bad-port")
	t.Setenv("HTTPS_PROXY", proxy.URL)
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	t.Setenv("REQUEST_METHOD", "")
	previous := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previous })
	http.DefaultTransport = &http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr != proxy.Listener.Addr().String() {
			t.Errorf("unexpected direct dial: %s", addr)
			return nil, fmt.Errorf("direct dial to %s", addr)
		}
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}}

	app := newTestEngine(t, Config{Share: ShareDependencies{
		Peers:       func() (SharePeers, error) { return &facadePeers{}, nil },
		PollNetwork: func(ctx context.Context, _ func()) { <-ctx.Done() },
	}})
	for _, tc := range []struct {
		relay string
		want  FailureCode
	}{
		{"http://self-hosted.invalid", FailureProxyConfig},
		{"https://self-hosted.invalid", FailureProxyAuth},
	} {
		t.Run(string(tc.want), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), shareStartupTestTimeout)
			defer cancel()
			task, err := app.StartShare(ctx, ShareRequest{
				Source:      tempShareSource(t),
				RelayIntent: relayprofile.UseExplicit([]relayprofile.Candidate{{PublicURL: tc.relay}}),
			})
			if err != nil {
				t.Fatal(err)
			}
			defer task.StopShare()
			_, readyErr := task.Ready(ctx)
			result, err := task.Wait(ctx)
			if err != nil || result.Outcome != OutcomeFailed || result.FailureClass != FailureNetwork {
				t.Fatalf("share outcome=%v class=%v wait=%v", result.Outcome, result.FailureClass, err)
			}
			for phase, cause := range map[string]error{"ready": readyErr, "settled": result.Err} {
				failure, ok := DescribeFailure(cause)
				if cause == nil || !ok || failure.Code != tc.want || strings.Contains(cause.Error(), "proxy-secret") {
					t.Errorf("%s: expected redacted %s, got %s", phase, tc.want, failure.Code)
				}
			}
			var attempts int
			for observation := range task.Observations() {
				if event, ok := observation.Event.(RelayRecovery); ok && event.State == RelayRecoveryStarted {
					attempts++
				}
			}
			if attempts != 1 {
				t.Fatalf("registration attempts=%d, want 1", attempts)
			}
		})
	}
	if got := connects.Load(); got != 1 {
		t.Fatalf("proxy CONNECT requests=%d, want 1", got)
	}
}
