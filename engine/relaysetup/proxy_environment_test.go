package relaysetup

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestEnvironmentProxyRouting(t *testing.T) {
	const (
		console = "https://console.example.org"
		lan     = "https://192.168.1.25"
		broken  = "127.0.0.1:bad"
		local   = "127.0.0.1:7890"
	)
	for _, tc := range []struct {
		name, target, address, noProxy string
		direct                         addressConstraint
		route                          requestRoute
		wantProxy                      string
	}{
		{"not configured", console, "", "", publicOnDirectDial, routePublicDial, ""},
		{"bare address", console, local, "", publicOnDirectDial, routeProxy, "http://" + local},
		{"hostname only", console, "proxy.example", "", publicOnDirectDial, routeProxy, "http://proxy.example"},
		{"trailing slash", console, "http://localhost:8080/", "", publicOnDirectDial, routeProxy, "http://localhost:8080/"},
		{"authenticated proxy", console, "user:p%40ss@localhost:7890", "", publicOnDirectDial, routeProxy, "http://user:p%40ss@localhost:7890"},
		{"SOCKS with IPv6", console, "socks5h://[::1]:1080", "", publicOnDirectDial, routeProxy, "socks5h://[::1]:1080"},
		{"LAN follows proxy", lan, local, "", userNetwork, routeProxy, "http://" + local},
		{"LAN exclusion", lan, broken, "192.168.0.0/16", userNetwork, routeUserNetwork, ""},
		{"domain and port", console, broken, ".example.org:443", publicOnDirectDial, routePublicDial, ""},
		{"wildcard", console, "http://proxy.example:bad", "*", publicOnDirectDial, routePublicDial, ""},
		{"localhost", "https://localhost:8443", broken, "", userNetwork, routeUserNetwork, ""},
		{"IPv4 loopback", "https://127.0.0.1", broken, "", userNetwork, routeUserNetwork, ""},
		{"IPv6 loopback", "https://[::1]", broken, "", userNetwork, routeUserNetwork, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := map[string]string{"HTTPS_PROXY": tc.address, "NO_PROXY": tc.noProxy}
			network := Network{proxy: environmentProxy(func(key string) string { return env[key] })}
			r, err := network.routeRequest(httptest.NewRequest(http.MethodGet, tc.target, nil), tc.direct)
			if err != nil || r.route != tc.route {
				t.Fatal(r.route, err)
			}
			proxy, err := selectedProxy(r.req)
			var got string
			if proxy != nil {
				got = proxy.String()
			}
			if err != nil || got != tc.wantProxy {
				t.Fatalf("selected %q, want %q (error %v)", got, tc.wantProxy, err)
			}
		})
	}
}

func TestMalformedProxyOnlyBlocksMatchingRequests(t *testing.T) {
	for _, raw := range []string{
		"127.0.0.1:bad", "bad proxy:8080", "http://", "http://proxy.example:bad", "http://:8080",
		"http://proxy.example:0", "proxy.example:65536", "ftp://proxy.example", "http:/", "socks5://host:1:2",
		"http://proxy.example:8080/not-an-endpoint", "http://proxy.example:8080?host=other.example",
	} {
		t.Run(raw, func(t *testing.T) {
			env := map[string]string{"https_proxy": raw, "no_proxy": "console.example.org:8443"}
			network := Network{proxy: environmentProxy(func(key string) string { return env[key] })}
			req := httptest.NewRequest(http.MethodPost, "https://console.example.org", nil)
			if _, err := network.routeRequest(req, publicOnDirectDial); ConnectionProblemOf(err) != problemProxyConfig {
				t.Fatalf("wanted proxy configuration error, got %v", err)
			}
			req.URL.Host = "console.example.org:8443"
			if r, err := network.routeRequest(req, publicOnDirectDial); err != nil || r.route != routePublicDial {
				t.Fatal("proxy error blocked an excluded port", r.route, err)
			}
		})
	}
}

func TestEnvironmentProxyPrecedence(t *testing.T) {
	env := map[string]string{
		"HTTP_PROXY": "http://", "HTTPS_PROXY": "https://proxy.example:8443", "https_proxy": "http://",
		"NO_PROXY": "other.example", "no_proxy": "*", "REQUEST_METHOD": "GET",
	}
	network := Network{proxy: environmentProxy(func(key string) string { return env[key] })}
	proxy, err := network.proxyFor(httptest.NewRequest(http.MethodGet, "https://relay.example", nil))
	if err != nil || proxy == nil || proxy.String() != env["HTTPS_PROXY"] {
		t.Fatal(proxy, err)
	}
	env["HTTP_PROXY"] = "localhost:3128"
	network = Network{proxy: environmentProxy(func(key string) string { return env[key] })}
	if _, err := network.proxyFor(httptest.NewRequest(http.MethodGet, "http://relay.example", nil)); ConnectionProblemOf(err) != problemProxyConfig {
		t.Fatal("CGI accepted HTTP_PROXY", err)
	}
}

func TestMalformedEnvironmentProxyDuringInstallation(t *testing.T) {
	const secret = "sensitive-proxy-password"
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	t.Setenv("HTTPS_PROXY", "http://user:"+secret+"@proxy.example:bad")
	network := NewNetwork(nil)
	blocked := fakeHTTP(func(*http.Request) (*http.Response, error) {
		t.Fatal("malformed proxy reached the transport")
		return nil, nil
	})
	network.client, network.public = blocked, blocked
	store := &memoryStore{saved: pendingCredential(time.Now())}
	pending := store.saved.onlyPairing()
	var logs bytes.Buffer
	service := New(Dependencies{
		Network: network, Store: store, Log: slog.New(slog.NewJSONHandler(&logs, nil)),
		Wait: func(context.Context, time.Duration) error {
			t.Fatal("retried an invalid proxy")
			return nil
		},
	})
	_, err := service.Run(t.Context(), Request{URL: pending.RelayURL, Operation: AddProfile}, nil)
	if ConnectionProblemOf(err) != problemProxyConfig {
		t.Fatalf("unexpected connection problem %q", ConnectionProblemOf(err))
	}
	if strings.Contains(err.Error()+logs.String(), secret) {
		t.Fatal("proxy credentials reached a diagnostic")
	}
	if recovery := setupRecovery(t, err); recovery.Action != RecoveryContinue || recovery.OperationID != pending.OperationID ||
		store.saved.onlyPairing() == nil || store.saved.onlyPairing().credential() != pending.credential() {
		t.Fatal("lost the claimed credential")
	}

	// A broken proxy can block discovery, but it must not prevent offline import.
	key := Request{URL: "https://other.example", Operation: AddProfile, AccessKey: "existing-key"}
	if _, err := service.Run(t.Context(), key, nil); err != nil || len(store.saved.Profiles) != 2 ||
		store.saved.Profiles[1].AccessKey != key.AccessKey || store.saved.PendingFor(pending.RelayURL) == nil {
		t.Fatal("offline import failed or displaced a pending installation", err)
	}
}
