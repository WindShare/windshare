package relaysetup

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func TestDefaultNetworkIndependentOfGlobalTransport(t *testing.T) {
	original := http.DefaultTransport
	http.DefaultTransport = struct{ http.RoundTripper }{original}
	defer func() { http.DefaultTransport = original }()
	service := New(Dependencies{})
	if service.dependencies.Network.client == nil {
		t.Fatal("no client")
	}
}

func TestProxyHandshakeFailuresPreserveInstallation(t *testing.T) {
	for _, tc := range []struct {
		name, scheme, reply string
		problem             ConnectionProblem
		retries             int
	}{
		{"HTTP proxy configured as HTTPS", "https", "HTTP/1.1 400 Bad Request\r\n\r\n", problemProxyConfig, 0},
		{"SOCKS authentication unavailable", "socks5", "\x05\xff", problemProxyAuth, 0},
		{"invalid CONNECT response", "http", "unexpected protocol\r\n\r\n", problemProxy, maximumProxyRetries},
		{"proxy restarting", "http", "", problemProxy, maximumProxyRetries},
		{"temporary outage", "http", "HTTP/1.1 503 Unavailable\r\n\r\n", problemProxy, maximumProxyRetries},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var dials atomic.Int32
			transport := &http.Transport{
				Proxy: http.ProxyURL(&url.URL{Scheme: tc.scheme, Host: "proxy.example:8080"}),
				DialContext: func(_ context.Context, _, addr string) (net.Conn, error) {
					if addr != "proxy.example:8080" {
						t.Errorf("unexpected direct connection to %s", addr)
					}
					dials.Add(1)
					if tc.reply == "" {
						return nil, syscall.ECONNREFUSED
					}
					client, proxy := net.Pipe()
					go func() {
						defer proxy.Close()
						// Read the client's greeting before sending a scripted local reply.
						if _, err := proxy.Read(make([]byte, 4096)); err == nil {
							_, _ = proxy.Write([]byte(tc.reply))
						}
					}()
					return client, nil
				},
			}
			store := &memoryStore{saved: pendingCredential(time.Now())}
			initial := store.saved.Pending
			waits := 0
			service := New(Dependencies{Store: store, Network: NewNetwork(transport),
				Wait: func(_ context.Context, delay time.Duration) error {
					waits++
					if waits > tc.retries || delay != defaultRetryDelay {
						t.Fatalf("unexpected retry %d after %v", waits, delay)
					}
					return nil
				},
			})
			_, err := service.Run(t.Context(), Request{URL: initial.RelayURL, Operation: AddProfile}, nil)
			if got := ConnectionProblemOf(err); got != tc.problem || waits != tc.retries || int(dials.Load()) != waits+1 {
				t.Fatalf("problem=%q attempts=%d waits=%d err=%v", got, dials.Load(), waits, err)
			}
			if setupRecovery(t, err).Action != RecoveryContinue || store.saved.Pending != initial {
				t.Fatal("stopping automatic retries displaced the existing installation")
			}
		})
	}
}

func TestProxyRestartRecoversWithoutLosingApproval(t *testing.T) {
	store := &memoryStore{saved: pendingCredential(time.Now())}
	pending := store.saved.Pending
	pending.phase = awaiting{Enrollment: pending.enrollment()}
	refused := &net.OpError{Op: "proxyconnect", Net: "tcp", Err: syscall.ECONNREFUSED}
	// The two outages together exceed one retry budget. A successful poll
	// between them must start a fresh one.
	var claims, installs int
	network := fakeNetwork(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/api/enrollments/claim":
			claims++
			if claims <= maximumProxyRetries {
				return nil, refused
			}
			if claims == maximumProxyRetries+1 {
				return response(http.StatusBadRequest, apiFailure{ErrorCode: codeAuthorizationPending})
			}
			if claims == maximumProxyRetries+2 {
				return nil, refused
			}
			return response(http.StatusOK, credentialResponse{ID: "credential", AccessKey: "paired"})
		case "/api/enrollments/installed":
			installs++
			if installs == 1 {
				return nil, refused
			}
			return response(http.StatusOK, struct{}{})
		default:
			t.Fatal("pairing restarted", req.URL)
			return nil, nil
		}
	})
	network.proxy = http.ProxyURL(&url.URL{Scheme: "http", Host: "proxy.example:8080"})
	service := New(Dependencies{Store: store, Network: network, Wait: func(_ context.Context, delay time.Duration) error {
		if delay != defaultRetryDelay {
			t.Fatal("unexpected retry delay", delay)
		}
		return nil
	}})
	result, err := service.Run(t.Context(), Request{URL: pending.RelayURL, Operation: AddProfile}, nil)
	if err != nil || result.CredentialID != "credential" || store.saved.Pending != nil {
		t.Fatal("pairing did not recover", err)
	}
}

func TestProxyOutageWhilePollingResumesOnExplicitRetry(t *testing.T) {
	store := &memoryStore{saved: pendingCredential(time.Now())}
	pending := store.saved.Pending
	pending.phase = awaiting{Enrollment: pending.enrollment()}
	offline := true
	waits := 0
	network := fakeNetwork(func(req *http.Request) (*http.Response, error) {
		if offline {
			return nil, proxyRejection(http.StatusServiceUnavailable)
		}
		switch req.URL.Path {
		case "/api/enrollments/claim":
			return response(http.StatusOK, credentialResponse{ID: "credential", AccessKey: "paired"})
		case "/api/enrollments/installed":
			return response(http.StatusOK, struct{}{})
		}
		return nil, errors.New("unexpected restart")
	})
	network.proxy = http.ProxyURL(&url.URL{Scheme: "http", Host: "proxy.example:8080"})
	service := New(Dependencies{Store: store, Network: network, Wait: func(context.Context, time.Duration) error {
		waits++
		if waits > maximumProxyRetries {
			t.Fatal("retry limit ignored")
		}
		return nil
	}})
	request := Request{URL: pending.RelayURL, Operation: AddProfile}
	_, err := service.Run(t.Context(), request, nil)
	if !ConnectionProblemOf(err).IsProxy() || waits != maximumProxyRetries || setupRecovery(t, err).Action != RecoveryContinue || store.saved.Pending != pending {
		t.Fatal(err, waits)
	}
	offline = false
	if _, err = service.Run(t.Context(), request, nil); err != nil || store.saved.Pending != nil {
		t.Fatal("retry did not finish", err)
	}
}
