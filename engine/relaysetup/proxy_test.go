package relaysetup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/windshare/windshare/core/diagnostics"
)

func rejectingProxy(t *testing.T, status int) (*url.URL, *atomic.Int32) {
	t.Helper()
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			t.Errorf("unexpected proxy method %s", r.Method)
		}
		attempts.Add(1)
		w.WriteHeader(status)
	}))
	t.Cleanup(server.Close)
	proxy, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	return proxy, &attempts
}

func TestProxyAuthStopsPairingAndAllowsKeyImport(t *testing.T) {
	for _, stage := range []string{"fresh", "awaiting", "installing"} {
		t.Run(stage, func(t *testing.T) {
			proxy, attempts := rejectingProxy(t, http.StatusProxyAuthRequired)
			now := time.Unix(100, 0)
			saved := pendingCredential(now)
			pending := saved.onlyPairing()
			relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					t.Errorf("unexpected relay request %s", r.Method)
				}
				_ = json.NewEncoder(w).Encode(discovery{Version: 1, Access: "restricted",
					RelayURL: "http://" + r.Host, ConsoleURL: pending.ConsoleURL})
			}))
			defer relay.Close()
			pending.RelayURL, pending.ApprovedConsoleOrigin = relay.URL, pending.ConsoleURL
			switch stage {
			case "fresh":
				saved.pairings = nil
			case "awaiting":
				pending.phase = awaiting{Enrollment: pending.enrollment()}
			}

			store := &memoryStore{saved: saved}
			var logs bytes.Buffer
			selections := 0
			service := New(Dependencies{
				Store: store, Now: func() time.Time { return now },
				Log: slog.New(slog.NewJSONHandler(&logs, nil)),
				Network: NewNetwork(&http.Transport{Proxy: func(req *http.Request) (*url.URL, error) {
					if req.Method == http.MethodGet {
						return nil, nil
					}
					selections++
					return proxy, nil
				}}),
				Wait: func(context.Context, time.Duration) error {
					t.Fatal("authentication requires user intervention")
					return nil
				},
			})
			request := Request{URL: relay.URL, DeviceName: "Laptop", Operation: AddProfile, TrustedConsoleOrigin: pending.ConsoleURL}
			_, err := service.Run(t.Context(), request, nil)
			if ConnectionProblemOf(err) != problemProxyAuth || attempts.Load() != 1 || selections != 1 {
				t.Fatalf("err=%v, CONNECTs=%d, selections=%d", err, attempts.Load(), selections)
			}
			if !strings.Contains(logs.String(), `"proxy_status":407`) {
				t.Fatalf("missing proxy status: %s", logs.String())
			}
			recovery := setupRecovery(t, err)
			key := Request{URL: relay.URL, Operation: AddProfile, AccessKey: "replacement"}
			if stage == "fresh" {
				if recovery.Action != RecoveryRestart || store.saved.onlyPairing() != nil {
					t.Fatal("unsent enrollment blocked key import", recovery)
				}
			} else {
				if recovery.Action != RecoveryContinue || recovery.OperationID != pending.OperationID ||
					store.saved.onlyPairing() == nil || store.saved.onlyPairing().phase.stage() != stage {
					t.Fatal("lost the pairing receipt", recovery)
				}
				if _, err := service.Run(t.Context(), key, nil); !errors.Is(err, ErrPendingSetup) {
					t.Fatal("plain key import displaced the pairing", err)
				}
				key.Replacement = recovery.Replacement()
			}
			result, err := service.Run(t.Context(), key, nil)
			if err != nil || store.saved.onlyPairing() != nil || len(store.saved.Profiles) != 2 || store.saved.Profiles[1].AccessKey != key.AccessKey {
				t.Fatal("manual installation failed", err)
			}
			work, tracked := store.saved.revocationFor(relay.URL)
			if tracked != (stage == "installing") || result.RevocationPending != tracked || (tracked && work != pending.revocation()) {
				t.Fatal("incorrect cleanup after proxy failure", tracked, result.RevocationPending)
			}
		})
	}
}

func TestTemporaryProxyFailureReevaluatesRouteOnRetry(t *testing.T) {
	proxy, attempts := rejectingProxy(t, http.StatusServiceUnavailable)
	saved := pendingCredential(time.Now())
	saved.onlyPairing().RelayConstraint = publicOnDirectDial
	store := &memoryStore{saved: saved}
	stream, err := diagnostics.NewStream(4, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	waits, selections := 0, 0
	network := NewNetwork(&http.Transport{Proxy: func(*http.Request) (*url.URL, error) {
		selections++
		if waits == 0 {
			return proxy, nil
		}
		return nil, nil
	}})
	network.public = fakeHTTP(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/api/enrollments/installed" || waits != 1 {
			t.Fatal("unexpected direct retry", req.URL)
		}
		return response(http.StatusOK, struct{}{})
	})
	service := New(Dependencies{
		Store: store, Diagnostics: stream.Sink(), Network: network,
		Wait: func(_ context.Context, delay time.Duration) error {
			waits++
			if waits != 1 || delay != defaultRetryDelay {
				t.Fatal("unexpected backoff", waits, delay)
			}
			return nil
		},
	})
	result, err := service.Run(t.Context(), Request{URL: saved.onlyPairing().RelayURL, Operation: AddProfile}, nil)
	if err != nil || result.CredentialID != "credential" || attempts.Load() != 1 || selections != 2 || store.saved.onlyPairing() != nil {
		t.Fatal(err, result.CredentialID, attempts.Load(), selections)
	}
	stream.Close()
	first, second := (<-stream.Records()).Payload(), (<-stream.Records()).Payload()
	if first.Get("operation_id").Text() != saved.onlyPairing().OperationID || second.Get("operation_id").Text() != saved.onlyPairing().OperationID ||
		first.Get("route").Text() != string(routeProxy) || first.Get("proxy_status").Uint() != http.StatusServiceUnavailable ||
		second.Get("route").Text() != string(routePublicDial) || !second.Get("success").Bool() {
		t.Fatal("diagnostics lost the route change", first, second)
	}
}

func TestProxySelectionFailureDuringInstallation(t *testing.T) {
	const secret = "sensitive-proxy-config"
	invalid := errors.New(secret)
	store := &memoryStore{saved: pendingCredential(time.Now())}
	var logs bytes.Buffer
	service := New(Dependencies{
		Store: store, Log: slog.New(slog.NewJSONHandler(&logs, nil)),
		Network: NewNetwork(&http.Transport{Proxy: func(*http.Request) (*url.URL, error) { return nil, invalid }}),
		Wait: func(context.Context, time.Duration) error {
			t.Fatal("configuration error retried")
			return nil
		},
	})
	_, err := service.Run(t.Context(), Request{URL: store.saved.onlyPairing().RelayURL, Operation: AddProfile}, nil)
	if !errors.Is(err, invalid) || ConnectionProblemOf(err) != problemProxyConfig || setupRecovery(t, err).Action != RecoveryContinue {
		t.Fatal(err)
	}
	if strings.Contains(err.Error()+logs.String(), secret) {
		t.Fatal("proxy selector detail leaked")
	}
}

func TestProxyFailureRetryPolicy(t *testing.T) {
	for _, tc := range []struct {
		name  string
		err   error
		retry bool
	}{
		{"forbidden", proxyRejection(http.StatusForbidden), false},
		{"unsupported CONNECT", proxyRejection(http.StatusNotImplemented), false},
		{"timeout", proxyRejection(http.StatusRequestTimeout), true},
		{"rate limited", proxyRejection(http.StatusTooManyRequests), true},
		{"refused", proxyConnectFailure(&net.OpError{Op: "proxyconnect", Err: syscall.ECONNREFUSED}), true},
		{"dns not found", proxyConnectFailure(&net.OpError{Op: "proxyconnect", Err: &net.DNSError{IsNotFound: true}}), true},
		{"dial timeout", proxyConnectFailure(&net.OpError{Op: "proxyconnect", Err: context.DeadlineExceeded}), true},
		{"socks nil inner error", proxyConnectFailure(&net.OpError{Op: "socks connect"}), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, retry := transientFailure(installing{}, tc.err)
			if retry != tc.retry || !ConnectionProblemOf(tc.err).IsProxy() {
				t.Fatal(tc.err, retry)
			}
		})
	}
}
