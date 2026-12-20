package relaysetup

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"slices"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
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

func TestProxyHandshakeFailuresPreservePairing(t *testing.T) {
	start := time.Now()
	lastRetryAt := installationRecoveryWindow - defaultRetryDelay
	for _, tc := range []struct {
		name, scheme, reply string
		problem             ConnectionProblem
		recovery            time.Duration
	}{
		{"HTTP proxy configured as HTTPS", "https", "HTTP/1.1 400 Bad Request\r\n\r\n", problemProxyConfig, 0},
		{"HTTP proxy configured as SOCKS5", "socks5", "HTTP/1.1 400 Bad Request\r\n\r\n", problemProxyConfig, 0},
		{"wrong SOCKS version", "socks5h", "\x04\x00", problemProxyConfig, 0},
		{"truncated SOCKS greeting", "socks5", "H", problemProxy, lastRetryAt},
		{"SOCKS authentication unavailable", "socks5", "\x05\xff", problemProxyAuth, 0},
		{"invalid CONNECT response", "http", "unexpected protocol\r\n\r\n", problemProxy, lastRetryAt},
		{"target disconnects after CONNECT", "http", "HTTP/1.1 200 OK\r\n\r\n", problemUnreachable, lastRetryAt},
		{"proxy restarting", "http", "", problemProxy, lastRetryAt},
		{"temporary outage", "http", "HTTP/1.1 503 Unavailable\r\n\r\n", problemProxy, lastRetryAt},
	} {
		check := func(t *testing.T, saved Snapshot) {
			t.Helper()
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
			now := start
			store := &memoryStore{saved: saved}
			initial := store.saved.onlyPairing()
			waits := 0
			service := New(Dependencies{Store: store, Network: NewNetwork(transport),
				Now: func() time.Time { return now },
				Wait: func(_ context.Context, delay time.Duration) error {
					waits++
					now = now.Add(delay)
					if now.Sub(start) > tc.recovery || delay != defaultRetryDelay {
						t.Fatalf("unexpected retry %d after %v", waits, delay)
					}
					return nil
				},
			})
			_, err := service.Run(t.Context(), Request{URL: initial.RelayURL, Operation: AddProfile}, nil)
			if got := ConnectionProblemOf(err); got != tc.problem || now.Sub(start) != tc.recovery || dials.Load() == 0 {
				t.Fatalf("problem=%q attempts=%d waits=%d err=%v", got, dials.Load(), waits, err)
			}
			if tc.recovery == 0 && dials.Load() != 1 {
				t.Fatalf("expected a single proxy handshake, got %d", dials.Load())
			}
			if setupRecovery(t, err).Action != RecoveryContinue || !unchangedAfterResume(initial, store.saved.onlyPairing()) {
				t.Fatal("stopping automatic retries displaced the existing pairing")
			}
		}
		t.Run(tc.name+"/installing", func(t *testing.T) {
			check(t, pendingCredential(start))
		})
		// Retrying an outage until approval expires would legitimately clear the pairing.
		if tc.recovery == 0 {
			t.Run(tc.name+"/awaiting", func(t *testing.T) {
				saved := pendingCredential(start)
				pending := saved.onlyPairing()
				pending.phase = awaiting{Enrollment: pending.enrollment()}
				check(t, saved)
			})
		}
	}
}

func TestProxyOutageRecoversWithinEachPhase(t *testing.T) {
	for _, duration := range []time.Duration{12 * time.Second, 45 * time.Second} {
		t.Run(duration.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				store := &memoryStore{saved: pendingCredential(start)}
				pending := store.saved.onlyPairing()
				pending.phase = awaiting{Enrollment: pending.enrollment()}
				var installingAt time.Time
				var changes []PollingChange
				refused := &net.OpError{Op: "proxyconnect", Net: "tcp", Err: syscall.ECONNREFUSED}
				network := fakeNetwork(func(req *http.Request) (*http.Response, error) {
					switch req.URL.Path {
					case "/api/enrollments/claim":
						if time.Since(start) < duration {
							return nil, refused
						}
						if time.Since(start) < duration+5*time.Second {
							return response(http.StatusAccepted, apiFailure{ErrorCode: codeAuthorizationPending})
						}
						return response(http.StatusOK, credentialResponse{ID: "credential", AccessKey: "paired"})
					case "/api/enrollments/installed":
						if installingAt.IsZero() {
							installingAt = time.Now()
						}
						if time.Since(installingAt) < 12*time.Second {
							return nil, refused
						}
						return response(http.StatusOK, struct{}{})
					default:
						t.Fatal("pairing restarted", req.URL)
						return nil, nil
					}
				})
				network.proxy = http.ProxyURL(&url.URL{Scheme: "http", Host: "proxy.example:8080"})
				service := New(Dependencies{Store: store, Network: network})
				result, err := service.Run(t.Context(), Request{URL: pending.RelayURL, Operation: AddProfile}, func(p Progress) {
					if p.PollingChange != "" {
						changes = append(changes, p.PollingChange)
					}
				})
				if err != nil || result.CredentialID != "credential" || store.saved.onlyPairing() != nil || time.Since(installingAt) != 15*time.Second {
					t.Fatal("did not recover automatically", err, time.Since(start))
				}
				if !slices.Equal(changes, []PollingChange{PollRetrying, PollRecovered, PollRetrying}) {
					t.Fatalf("polling feedback = %v", changes)
				}
			})
		})
	}
}

func TestInstallationOutageResumesOnExplicitRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		store := &memoryStore{saved: pendingCredential(start)}
		pending := store.saved.onlyPairing()
		// The original approval may expire after the server accepted the
		// installation but before the acknowledgment reached this device.
		setExpiry(pending, start.Add(10*time.Second).UnixMilli())
		offline := true
		attempts := 0
		network := fakeNetwork(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path != "/api/enrollments/installed" {
				t.Fatal("pairing restarted", req.URL)
			}
			if !offline {
				return response(http.StatusOK, struct{}{})
			}
			if time.Since(start) >= installationRecoveryWindow {
				t.Fatal("retried outside the recovery window")
			}
			attempts++
			switch attempts % 3 {
			case 0:
				return nil, errors.New("connection lost")
			case 1:
				return nil, proxyRejection(http.StatusServiceUnavailable)
			default:
				return response(http.StatusServiceUnavailable, struct{}{})
			}
		})
		network.proxy = func(*http.Request) (*url.URL, error) {
			if attempts%3 == 0 {
				return &url.URL{Scheme: "http", Host: "proxy.example:8080"}, nil
			}
			return nil, nil
		}
		service := New(Dependencies{Store: store, Network: network})
		request := Request{URL: pending.RelayURL, Operation: AddProfile}
		_, err := service.Run(t.Context(), request, nil)
		if time.Since(start) != installationRecoveryWindow-defaultRetryDelay || attempts != 6 || setupRecovery(t, err).Action != RecoveryContinue || !unchangedAfterResume(pending, store.saved.onlyPairing()) {
			t.Fatal(err, time.Since(start), attempts)
		}
		offline = false
		if _, err = service.Run(t.Context(), request, nil); err != nil || store.saved.onlyPairing() != nil {
			t.Fatal("retry did not finish", err)
		}
	})
}
