package relaysetup

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/netip"
	"net/url"
	"testing"
	"time"

	"github.com/windshare/windshare/connectivity/proxyroute"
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
		name, peer                string
		proxy, publicOnDirectDial bool
	}{
		{name: "public HTTPS", peer: "1.1.1.1", publicOnDirectDial: true},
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
			client := func(public bool) httpClient {
				return fakeHTTP(func(r *http.Request) (*http.Response, error) {
					if r.Method == http.MethodGet && !public {
						gets++
						observePeer(r, tc.peer)
						return response(200, discovery{Version: 1, Access: "restricted", RelayURL: relay, ConsoleURL: relay + "/admin"})
					}
					if public != tc.publicOnDirectDial || r.Method != http.MethodPost {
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
			deps := Dependencies{Store: store, Network: Network{client: client(false), public: client(true)}, Now: func() time.Time { return now }}
			if tc.proxy {
				deps.Network.proxy = http.ProxyURL(&url.URL{Scheme: "http", Host: net.JoinHostPort(tc.peer, "8080")})
			}
			result, err := New(deps).Run(t.Context(), Request{URL: relay, DeviceName: "Laptop", Operation: AddProfile}, nil)
			if err != nil || gets != 1 || posts != 3 || result.CredentialID != "id" || store.saved.onlyInstallation() != nil {
				t.Fatal(err, gets, posts, result.CredentialID)
			}
		})
	}
}

func TestSameOriginPairingPinsPublicAddressesForUserDNSNames(t *testing.T) {
	for _, host := range []string{"relay", "relay.internal"} {
		t.Run(host, func(t *testing.T) {
			relay := "https://" + host
			public := netip.MustParseAddr("1.1.1.1")
			dialed := errors.New("stopped at public dial")
			for _, ip := range []netip.Addr{public, netip.MustParseAddr("10.0.0.1")} {
				policy := publicdial.Policy{
					Lookup: func(_ context.Context, _, name string) ([]netip.Addr, error) {
						if name != host {
							t.Errorf("resolved %s, want %s", name, host)
						}
						return []netip.Addr{ip}, nil
					},
					Dial: func(_ context.Context, _, addr string) (net.Conn, error) {
						if addr != "1.1.1.1:443" {
							t.Errorf("unexpected dial %s", addr)
						}
						return nil, dialed
					},
				}
				network := Network{public: policy.PublicClient(), client: fakeHTTP(func(r *http.Request) (*http.Response, error) {
					if r.Method != http.MethodGet {
						t.Fatal("pairing lost its public constraint")
					}
					observePeer(r, public.String())
					return response(200, discovery{Version: 1, Access: "restricted", RelayURL: relay, ConsoleURL: relay + "/admin"})
				})}
				service := New(Dependencies{Store: &memoryStore{saved: prior()}, Network: network})
				_, err := service.Run(t.Context(), Request{URL: relay, DeviceName: "Laptop", Operation: AddProfile}, nil)
				want := dialed
				if ip != public {
					want = ErrPublicAddress
				}
				if !errors.Is(err, want) {
					t.Fatalf("DNS %s: got %v, want %v", ip, err, want)
				}
			}
		})
	}
}

func TestSeparateConsoleFollowsProxyAfterConsent(t *testing.T) {
	const relay, console = "https://relay.example", "https://console.example"
	now := time.Unix(100, 0)
	proxy := &url.URL{Scheme: "http", Host: "127.0.0.1:8080"}
	badProxy := errors.New("invalid proxy")
	store := &memoryStore{saved: prior()}
	proxyErr := false
	prompts, proxiedPosts, directPosts := 0, 0, 0
	deps := Dependencies{
		Store: store,
		Now:   func() time.Time { return now },
		Network: Network{
			proxy: func(r *http.Request) (*url.URL, error) {
				if r.URL.Host == "console.example" && proxyErr {
					return nil, badProxy
				}
				return proxy, nil
			},
			client: fakeHTTP(func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodGet && r.URL.Host == "relay.example" {
					return response(200, discovery{Version: 1, Access: "restricted", RelayURL: relay, ConsoleURL: console})
				}
				if r.Method != http.MethodPost || r.URL.Host != "console.example" {
					t.Fatalf("unexpected proxied request: %s %s", r.Method, r.URL)
				}
				if r.URL.Path == "/api/enrollments/installed" && (store.saved.onlyInstallation() == nil || store.saved.onlyInstallation().ApprovedConsoleOrigin != console) {
					t.Fatal("proxied request bypassed console consent")
				}
				proxiedPosts++
				switch r.URL.Path {
				case "/api/enrollments":
					return enrollmentReply(console, now)
				case "/api/enrollments/claim":
					return response(200, credentialResponse{ID: "id", AccessKey: "device-key"})
				case "/api/enrollments/installed":
					return response(200, struct{}{})
				}
				t.Fatalf("unexpected console path: %s", r.URL.Path)
				return nil, nil
			}),
			public: fakeHTTP(func(r *http.Request) (*http.Response, error) {
				directPosts++
				t.Fatalf("proxied console dialed directly: %s %s", r.Method, r.URL)
				return nil, nil
			}),
		},
	}
	base := Request{URL: relay, Operation: AddProfile, DeviceName: "Laptop"}
	service := New(deps)
	if _, err := service.Run(t.Context(), base, nil); !errors.Is(err, ErrConsoleConfirmation) || proxiedPosts != 0 || directPosts != 0 || store.saved.onlyInstallation() != nil {
		t.Fatal("unconfirmed proxied console bypassed consent", err, proxiedPosts, directPosts)
	}
	confirm := func(_ context.Context, prompt ConsoleConfirmation) error {
		want := ConsoleConfirmation{RelayBaseURL: relay, ConsoleOrigin: console, DeviceName: base.DeviceName}
		if prompt != want || proxiedPosts != 0 || store.saved.onlyInstallation() != nil {
			t.Fatalf("unexpected consent prompt: got %+v, want %+v", prompt, want)
		}
		prompts++
		return nil
	}
	confirmed := base
	confirmed.ConfirmConsole = confirm
	proxyErr = true
	if _, err := service.Run(t.Context(), confirmed, nil); !errors.Is(err, badProxy) || ConnectionProblemOf(err) != problemProxyConfig || prompts != 0 || proxiedPosts != 0 || store.saved.onlyInstallation() != nil {
		t.Fatal("broken proxy selector reached consent or dial", err, prompts, proxiedPosts)
	}
	proxyErr = false
	result, err := service.Run(t.Context(), confirmed, nil)
	if err != nil || result.CredentialID != "id" || prompts != 1 || proxiedPosts != 3 || directPosts != 0 || store.saved.onlyInstallation() != nil {
		t.Fatal("confirmed proxied console failed", err, result.CredentialID, prompts, proxiedPosts, directPosts)
	}
	reauth := base
	reauth.Operation = AuthorizeDevice
	if _, err := New(deps).Run(t.Context(), reauth, nil); err != nil || prompts != 1 || proxiedPosts != 6 || directPosts != 0 {
		t.Fatal("remembered proxied console failed", err, prompts, proxiedPosts, directPosts)
	}
}

func TestSeparateConsoleSwitchesBetweenDirectAndProxy(t *testing.T) {
	const relay, console = "https://relay.example", "https://console.example"
	now := time.Unix(100, 0)
	const fallback = "socks5://127.0.0.1:1080"
	env := map[string]string{
		"HTTP_PROXY": "http://127.0.0.1:8080", "ALL_PROXY": fallback, "NO_PROXY": "console.example",
	}
	getenv := func(name string) string { return env[name] }
	store := &memoryStore{saved: prior()}
	prompts, directPosts, proxiedPosts := 0, 0, 0
	lost := errors.New("lost response")
	deps := Dependencies{
		Store: store,
		Now:   func() time.Time { return now },
		Network: Network{
			proxy: proxyroute.Selector(getenv),
			client: fakeHTTP(func(r *http.Request) (*http.Response, error) {
				if proxy := proxyroute.Selected(r); proxy == nil || proxy.String() != fallback {
					t.Fatalf("expected ALL_PROXY for %s, got %v", r.URL.Host, proxy)
				}
				if r.Method == http.MethodGet && r.URL.Host == "relay.example" {
					return response(200, discovery{Version: 1, Access: "restricted", RelayURL: relay, ConsoleURL: console})
				}
				if r.Method != http.MethodPost || r.URL.Host != "console.example" {
					t.Fatalf("unexpected proxied request: %s %s", r.Method, r.URL)
				}
				proxiedPosts++
				switch r.URL.Path {
				case "/api/enrollments":
					return enrollmentReply(console, now)
				case "/api/enrollments/claim":
					return response(200, credentialResponse{ID: "id", AccessKey: "device-key"})
				case "/api/enrollments/installed":
					return response(200, struct{}{})
				}
				t.Fatalf("unexpected proxied path: %s", r.URL.Path)
				return nil, nil
			}),
			public: fakeHTTP(func(r *http.Request) (*http.Response, error) {
				if r.Method != http.MethodPost || r.URL.Host != "console.example" {
					t.Fatalf("unexpected direct request: %s %s", r.Method, r.URL)
				}
				directPosts++
				return nil, lost
			}),
		},
	}
	req := Request{
		URL: relay, Operation: AddProfile, DeviceName: "Laptop",
		ConfirmConsole: func(context.Context, ConsoleConfirmation) error { prompts++; return nil },
	}
	// A NO_PROXY exception for the console must keep direct public-IP pinning.
	if _, err := New(deps).Run(t.Context(), req, nil); !errors.Is(err, lost) || prompts != 1 || directPosts != 1 || proxiedPosts != 0 || store.saved.onlyInstallation() != nil {
		t.Fatal("direct NO_PROXY console did not use PublicHTTP", err, prompts, directPosts, proxiedPosts)
	}
	// A fresh enrollment asks again before using the newly configured proxy.
	delete(env, "NO_PROXY")
	deps.Network.proxy = proxyroute.Selector(getenv)
	result, err := New(deps).Run(t.Context(), req, nil)
	if err != nil || result.CredentialID != "id" || prompts != 2 || directPosts != 1 || proxiedPosts != 3 || store.saved.onlyInstallation() != nil {
		t.Fatal("resumed pairing did not switch to proxy", err, result.CredentialID, prompts, directPosts, proxiedPosts)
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
	deps := Dependencies{Store: store, Network: Network{public: public.PublicClient(), client: fakeHTTP(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodGet {
			t.Fatal("unexpected direct enrollment")
		}
		observePeer(r, "1.1.1.1")
		return response(200, discovery{Version: 1, Access: "restricted", RelayURL: address, ConsoleURL: address})
	})}}
	// Simulate losing the response after installation may have committed.
	original := deps.Network.public
	deps.Network.public = fakeHTTP(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/api/enrollments":
			return enrollmentReply(address, time.Now())
		case "/api/enrollments/claim":
			return response(200, credentialResponse{ID: "id", AccessKey: "device-key"})
		default:
			return response(200, "malformed acknowledgement")
		}
	})
	if _, err := New(deps).Run(t.Context(), Request{URL: address, Operation: AddProfile, DeviceName: "Test"}, nil); err == nil || store.saved.onlyInstallation() == nil {
		t.Fatal("missing recovery record", err)
	}
	deps.Network.public = original
	for pass := 1; pass <= 2; pass++ {
		_, err := New(deps).Run(t.Context(), Request{URL: address, Operation: AddProfile, DeviceName: "Test"}, nil)
		if !errors.Is(err, ErrPublicAddress) || lookups != pass {
			t.Fatalf("pass %d: %v, lookups=%d", pass, err, lookups)
		}
	}
}

func TestCancellationUsesCurrentProxyWithoutLosingPublicConstraint(t *testing.T) {
	const proxyAddress = "127.0.0.1:8787"
	proxy := http.ProxyURL(&url.URL{Scheme: "http", Host: proxyAddress})
	offline := errors.New("proxy unavailable")
	for _, tc := range []struct {
		name             string
		separate         bool
		constraint       addressConstraint
		directPublicDial bool
	}{
		{name: "user network", constraint: userNetwork},
		{name: "public discovery", constraint: publicOnDirectDial, directPublicDial: true},
		{name: "confirmed separate console", separate: true, constraint: userNetwork, directPublicDial: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			saved := pendingCredential(time.Unix(100, 0))
			saved.onlyInstallation().RelayConstraint = tc.constraint
			if tc.separate {
				saved.onlyInstallation().RelayURL = "https://relay.example"
				saved.onlyInstallation().ApprovedConsoleOrigin = saved.onlyInstallation().ConsoleURL
			}
			address := saved.onlyInstallation().RelayURL
			store := &memoryStore{saved: saved}
			network := NewNetwork(&http.Transport{
				Proxy: proxy,
				DialContext: func(_ context.Context, _, target string) (net.Conn, error) {
					if target != proxyAddress {
						t.Errorf("unexpected dial %s", target)
					}
					return nil, offline
				},
			})
			network.public = fakeHTTP(func(*http.Request) (*http.Response, error) {
				t.Fatal("cancellation bypassed the configured proxy")
				return nil, nil
			})
			service := New(Dependencies{Store: store, Network: network})
			if err := service.Cancel(t.Context(), address); !errors.Is(err, offline) || !errors.Is(err, ErrRevocationPending) {
				t.Fatal("incorrect cancellation outcome", err)
			}
			if work, ok := store.saved.revocationFor(address); !ok || work.RelayConstraint != tc.constraint || work.ApprovedConsoleOrigin != saved.onlyInstallation().ApprovedConsoleOrigin {
				t.Fatal("revocation lost its original authority")
			}
			// A later attempt on a direct network still enforces direct public-IP pinning.
			calls := 0
			client := func(public bool) httpClient {
				return fakeHTTP(func(r *http.Request) (*http.Response, error) {
					if public != tc.directPublicDial || r.URL.Path != "/api/enrollments/cancel" {
						t.Fatal("wrong revocation route", r.URL, public)
					}
					calls++
					return response(200, struct{}{})
				})
			}
			retry := New(Dependencies{Store: store, Network: Network{client: client(false), public: client(true)}})
			if err := retry.Cleanup(t.Context(), address); err != nil || calls != 1 || len(store.saved.revocations) != 0 {
				t.Fatal("could not settle revocation", err, calls)
			}
		})
	}
}
