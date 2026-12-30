// Package proxyenv selects the process proxy without silently treating a
// malformed configuration as permission to connect directly.
package proxyenv

import (
	"cmp"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"golang.org/x/net/http/httpproxy"
)

// Selector snapshots the process settings. Exclusions are applied per request,
// before parsing a proxy address which might not apply to this destination.
func Selector(getenv func(string) string) func(*http.Request) (*url.URL, error) {
	// Preserve net/http's uppercase precedence. The standalone x/net package
	// prefers lowercase when both spellings are present.
	value := func(name string) string {
		return cmp.Or(getenv(name), getenv(strings.ToLower(name)))
	}
	// A proxy can supply DNS for hosts that only resolve to synthetic addresses
	// locally. Apply the fallback before routing so NO_PROXY still governs each host.
	fallback := value("ALL_PROXY")
	addresses := map[string]string{
		"http":  cmp.Or(value("HTTP_PROXY"), fallback),
		"https": cmp.Or(value("HTTPS_PROXY"), fallback),
	}

	// httpproxy silently drops some malformed proxies and reparses others
	// with a different host. Give it a fixed URL solely to match exclusions.
	// Only the original setting can supply an address to the transport.
	const matchOnly = "http://proxy.invalid"
	rules := httpproxy.Config{
		HTTPProxy: matchOnly, HTTPSProxy: matchOnly,
		NoProxy: value("NO_PROXY"), CGI: getenv("REQUEST_METHOD") != "",
	}
	match := rules.ProxyFunc()
	return func(req *http.Request) (*url.URL, error) {
		raw := addresses[req.URL.Scheme]
		if raw == "" {
			return nil, nil
		}
		if selected, err := match(req.URL); err != nil || selected == nil {
			return nil, err
		}
		return parseProxyAddress(raw)
	}
}

func parseProxyAddress(raw string) (*url.URL, error) {
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	proxy, err := url.Parse(raw)
	// Parse errors can quote credentials, including in malformed userinfo.
	if err != nil || !Valid(proxy) || strings.HasSuffix(proxy.Host, ":") {
		return nil, errors.New("invalid proxy address")
	}
	// net/url permits multiple colons in non-HTTP hosts. SOCKS still
	// needs one unambiguous endpoint, with brackets around IPv6.
	if strings.Contains(proxy.Hostname(), ":") && !strings.HasPrefix(proxy.Host, "[") {
		return nil, errors.New("invalid proxy host")
	}
	if (proxy.Path != "" && proxy.Path != "/") || proxy.RawQuery != "" || proxy.Fragment != "" {
		return nil, errors.New("unexpected proxy path, query or fragment")
	}
	return proxy, nil
}

// Valid checks the authority of an environment or application-provided proxy.
func Valid(proxy *url.URL) bool {
	switch proxy.Scheme {
	case "http", "https", "socks5", "socks5h":
	default:
		return false
	}
	if proxy.Hostname() == "" {
		return false
	}
	if port := proxy.Port(); port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		return err == nil && n > 0
	}
	return true
}
