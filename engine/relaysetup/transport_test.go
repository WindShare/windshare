package relaysetup

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/netip"
	"net/url"
	"testing"
	"time"

	"github.com/windshare/windshare/connectivity/publicdial"
)

type discoveryConn struct {
	net.Conn
	ip string
}

func (c discoveryConn) RemoteAddr() net.Addr { return &net.TCPAddr{IP: net.ParseIP(c.ip), Port: 443} }

func observePeer(r *http.Request, ip string) {
	if trace := httptrace.ContextClientTrace(r.Context()); ip != "" && trace != nil && trace.GotConn != nil {
		trace.GotConn(httptrace.GotConnInfo{Conn: discoveryConn{ip: ip}})
	}
}

func TestSameOriginPairingUsesRelayNetwork(t *testing.T) {
	const relay = "https://node.example"
	now := time.Unix(100, 0)
	for _, tc := range []struct {
		name, peer        string
		proxy, publicOnly bool
	}{
		{name: "public HTTPS", peer: "1.1.1.1", publicOnly: true},
		{name: "private VPN", peer: "10.30.0.7"},
		{name: "shared address space", peer: "100.64.1.8"},
		{name: "fake IP", peer: "198.18.0.5"},
		{name: "public proxy", peer: "1.1.1.1", proxy: true},
		{name: "local proxy", peer: "127.0.0.1", proxy: true},
		{name: "client without tracing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &memoryStore{saved: prior()}
			gets, posts := 0, 0
			client := func(public bool) HTTPClient {
				return fakeHTTP(func(r *http.Request) (*http.Response, error) {
					if r.Method == http.MethodGet && !public {
						gets++
						observePeer(r, tc.peer)
						return response(200, discovery{Version: 1, Access: "restricted", RelayURL: relay, ConsoleURL: relay + "/admin"})
					}
					if public != tc.publicOnly || r.Method != http.MethodPost {
						t.Fatalf("unexpected request %s %s on public client=%t", r.Method, r.URL, public)
					}
					posts++
					switch r.URL.Path {
					case "/admin/api/enrollments":
						return enrollmentReply(relay, now)
					case "/admin/api/enrollments/claim":
						return response(200, credentialResponse{ID: "id", AccessKey: "device-key"})
					case "/admin/api/enrollments/installed":
						return response(200, struct{}{})
					}
					t.Fatal("unexpected request", r.URL)
					return nil, nil
				})
			}
			deps := Dependencies{Store: store, HTTP: client(false), PublicHTTP: client(true), Now: func() time.Time { return now }}
			if tc.proxy {
				deps.Proxy = http.ProxyURL(&url.URL{Scheme: "http", Host: net.JoinHostPort(tc.peer, "8080")})
			}
			result, err := New(deps).Run(t.Context(), Request{URL: relay, DeviceName: "Laptop", Operation: AddProfile}, nil)
			if err != nil || gets != 1 || posts != 3 || result.CredentialID != "id" || store.saved.Pending != nil {
				t.Fatal(err, gets, posts, result.CredentialID)
			}
		})
	}
}

func TestSeparateConsoleChecksItsOwnProxyBeforeConsent(t *testing.T) {
	const relay, console = "https://relay.example", "https://console.example"
	proxy := &url.URL{Scheme: "http", Host: "127.0.0.1:8080"}
	store := &memoryStore{saved: prior()}
	blocked := true
	prompts, posts := 0, 0
	offline := errors.New("offline")
	deps := Dependencies{
		Store: store,
		Proxy: func(r *http.Request) (*url.URL, error) {
			if r.URL.Host == "console.example" && !blocked {
				return nil, nil
			}
			return proxy, nil
		},
		HTTP: fakeHTTP(func(r *http.Request) (*http.Response, error) {
			if r.Method != http.MethodGet || r.URL.Host != "relay.example" {
				t.Fatal("unexpected proxy request", r.URL)
			}
			return response(200, discovery{Version: 1, Access: "restricted", RelayURL: relay, ConsoleURL: console})
		}),
		PublicHTTP: fakeHTTP(func(r *http.Request) (*http.Response, error) { posts++; return nil, offline }),
	}
	req := Request{URL: relay, Operation: AddProfile, DeviceName: "Laptop", ConfirmConsole: func(context.Context, ConsoleConfirmation) error { prompts++; return nil }}
	service := New(deps)
	if _, err := service.Run(t.Context(), req, nil); !errors.Is(err, ErrConsoleProxy) || prompts != 0 || posts != 0 || store.saved.Pending != nil {
		t.Fatal("blocked console reached consent or dial", err, prompts, posts)
	}
	if _, err := service.Run(t.Context(), Request{Operation: AddProfile, URL: relay, AccessKey: "manual"}, nil); err != nil || posts != 0 {
		t.Fatal("manual import blocked", err)
	}
	// A NO_PROXY exception for the console must not inherit the relay's proxy.
	blocked = false
	if _, err := service.Run(t.Context(), req, nil); !errors.Is(err, offline) || posts != 1 || prompts != 1 || store.saved.Pending == nil {
		t.Fatal("direct console unavailable", err, prompts, posts)
	}
	blocked = true
	_, err := New(deps).Run(t.Context(), req, nil)
	if !errors.Is(err, ErrConsoleProxy) || posts != 1 || prompts != 1 || store.saved.Pending == nil {
		t.Fatal("resumed request bypassed the proxy or lost its receipt", err, prompts, posts)
	}
	recovery := setupRecovery(t, err)
	if recovery.Action != RecoveryContinue || recovery.OperationID == "" {
		t.Fatal("missing replacement target", recovery)
	}
	key := Request{URL: relay, Operation: AddProfile, AccessKey: "replacement"}
	if _, err := service.Run(t.Context(), key, nil); !errors.Is(err, ErrPendingSetup) {
		t.Fatal("plain import abandoned a pairing", err)
	}
	key.ReplaceOperationID = recovery.OperationID
	result, err := service.Run(t.Context(), key, nil)
	if err != nil || result.RevocationPending || store.saved.Pending != nil || posts != 1 || prompts != 1 ||
		store.saved.Profiles[1].AccessKey != key.AccessKey {
		t.Fatal("proxy fallback failed or restarted browser authorization", err, prompts, posts)
	}
}

func TestPublicDiscoveryKeepsPublicDialPolicyOnResume(t *testing.T) {
	const address = "https://node.example"
	store := &memoryStore{saved: prior()}
	lookups := 0
	public := publicdial.Policy{
		Lookup: func(context.Context, string, string) ([]netip.Addr, error) {
			lookups++
			return []netip.Addr{netip.MustParseAddr("192.168.1.10")}, nil
		},
		Dial: func(context.Context, string, string) (net.Conn, error) {
			t.Fatal("unexpected connection")
			return nil, errors.New("unexpected connection")
		},
	}
	deps := Dependencies{Store: store, PublicHTTP: public.Client(), HTTP: fakeHTTP(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodGet {
			t.Fatal("unexpected direct enrollment")
		}
		observePeer(r, "1.1.1.1")
		return response(200, discovery{Version: 1, Access: "restricted", RelayURL: address, ConsoleURL: address})
	})}
	// A lost response leaves the original request eligible for replay.
	original := deps.PublicHTTP
	deps.PublicHTTP = fakeHTTP(func(*http.Request) (*http.Response, error) { return nil, errors.New("lost response") })
	if _, err := New(deps).Run(t.Context(), Request{URL: address, Operation: AddProfile, DeviceName: "Test"}, nil); err == nil || store.saved.Pending == nil {
		t.Fatal("missing recovery record", err)
	}
	deps.PublicHTTP = original
	for pass := 1; pass <= 2; pass++ {
		_, err := New(deps).Run(t.Context(), Request{URL: address, Operation: AddProfile, DeviceName: "Test"}, nil)
		if !errors.Is(err, ErrPublicAddress) || lookups != pass {
			t.Fatalf("pass %d: %v, lookups=%d", pass, err, lookups)
		}
		raw, err := json.Marshal(store.saved.Pending)
		if err != nil {
			t.Fatal(err)
		}
		store.saved.Pending = nil
		if err := json.Unmarshal(raw, &store.saved.Pending); err != nil {
			t.Fatal(err)
		}
	}
}

func TestCancellationUsesCurrentProxyWithoutLosingPublicConstraint(t *testing.T) {
	const proxyAddress = "127.0.0.1:8787"
	proxy := http.ProxyURL(&url.URL{Scheme: "http", Host: proxyAddress})
	offline := errors.New("proxy unavailable")
	for _, tc := range []struct {
		name       string
		constraint addressConstraint
		want       error
	}{
		{"user network", userNetwork, offline},
		{"public discovery", publicOnly, ErrConsoleProxy},
	} {
		t.Run(tc.name, func(t *testing.T) {
			saved := pendingCredential(time.Unix(100, 0))
			saved.Pending.RelayConstraint = tc.constraint
			address := saved.Pending.RelayURL
			store := &memoryStore{saved: saved}
			service := New(Dependencies{Store: store, Proxy: proxy, PublicHTTP: fakeHTTP(func(*http.Request) (*http.Response, error) {
				t.Fatal("cancellation bypassed the configured proxy")
				return nil, nil
			})})
			transport := service.dependencies.HTTP.(*http.Client).Transport.(*http.Transport)
			transport.DialContext = func(_ context.Context, _, target string) (net.Conn, error) {
				if target != proxyAddress {
					t.Errorf("unexpected dial %s", target)
				}
				return nil, offline
			}
			if err := service.Cancel(t.Context(), address); !errors.Is(err, tc.want) || !errors.Is(err, ErrRevocationPending) {
				t.Fatal("incorrect cancellation outcome", err)
			}
			if work, ok := store.saved.revocationFor(address); !ok || work.RelayConstraint != tc.constraint {
				t.Fatal("revocation lost its original constraint")
			}
			// A later attempt on a direct network can settle the saved receipt.
			calls := 0
			client := func(public bool) HTTPClient {
				return fakeHTTP(func(r *http.Request) (*http.Response, error) {
					if public != (tc.constraint == publicOnly) || r.URL.Path != "/api/enrollments/cancel" {
						t.Fatal("wrong revocation route", r.URL)
					}
					calls++
					return response(200, struct{}{})
				})
			}
			retry := New(Dependencies{Store: store, HTTP: client(false), PublicHTTP: client(true)})
			if err := retry.Cancel(t.Context(), address); err != nil || calls != 1 || len(store.saved.revocations) != 0 {
				t.Fatal("could not settle revocation", err, calls)
			}
		})
	}
}
