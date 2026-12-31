package proxyroute

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSelectorKeepsExclusionsAndSchemePrecedence(t *testing.T) {
	env := map[string]string{
		"HTTPS_PROXY": "localhost:3128", "https_proxy": "http://ignored.example",
		"all_proxy": "socks5h://[::1]:1080", "no_proxy": "excluded.example:443",
	}
	selectProxy := Selector(func(k string) string { return env[k] })
	clear(env)
	for target, want := range map[string]string{
		"https://relay.example":         "http://localhost:3128",
		"http://relay.example":          "socks5h://[::1]:1080",
		"https://excluded.example":      "",
		"https://excluded.example:8443": "http://localhost:3128",
	} {
		proxy, err := selectProxy(httptest.NewRequest(http.MethodGet, target, nil))
		if err != nil || (want == "") != (proxy == nil) || (proxy != nil && proxy.String() != want) {
			t.Errorf("target %s: proxy=%v err=%v", target, proxy, err)
		}
	}
}

func TestSelectorRejectsMalformedProxyWithoutCredentials(t *testing.T) {
	for _, raw := range []string{"user:secret@localhost:bad", "ftp://localhost:8080", "http://:7777",
		"http://proxy.example:0", "socks5://host:12:34", "http://proxy.example/path?token=secret"} {
		selectProxy := Selector(func(k string) string {
			if k == "ALL_PROXY" {
				return raw
			}
			return ""
		})
		proxy, err := selectProxy(httptest.NewRequest(http.MethodGet, "https://relay.example", nil))
		if proxy != nil || err == nil || strings.Contains(err.Error(), "secret") {
			t.Fatalf("invalid proxy was used, ignored or disclosed")
		}
	}
}
