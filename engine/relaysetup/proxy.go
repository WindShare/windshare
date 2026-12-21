package relaysetup

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"

	"golang.org/x/net/http/httpproxy"
)

const (
	problemProxy       ConnectionProblem = "proxy"
	problemProxyAuth   ConnectionProblem = "proxy_auth"
	problemProxyConfig ConnectionProblem = "proxy_config"
)

func (problem ConnectionProblem) IsProxy() bool {
	return problem == problemProxy || problem == problemProxyAuth || problem == problemProxyConfig
}

// The selector can include proxy credentials in its error. Preserve the cause
// for errors.Is, but only expose the failure category and CONNECT status.
type proxyFailure struct {
	problem ConnectionProblem
	status  int
	cause   error
}

func (failure *proxyFailure) Error() string {
	switch failure.problem {
	case problemProxyAuth:
		return "the proxy requires authentication. Check your proxy authentication method and credentials"
	case problemProxyConfig:
		return "could not use the configured proxy. Check its protocol, address and port"
	default:
		return "could not connect through the proxy. Check your network or proxy settings"
	}
}

func (failure *proxyFailure) Unwrap() error { return failure.cause }

func (failure *proxyFailure) diagnostic() slog.Attr {
	if failure.status != 0 {
		return slog.Int("proxy_status", failure.status)
	}
	return slog.String("proxy_problem", string(failure.problem))
}

func proxyRejection(status int) *proxyFailure {
	problem := problemProxy
	if status == http.StatusProxyAuthRequired {
		problem = problemProxyAuth
	}
	return &proxyFailure{problem: problem, status: status}
}

// Dialing the proxy and negotiating SOCKS produce typed errors. The HTTP
// CONNECT exchange needs separate observation when the response is malformed.
func proxyConnectFailure(err error) *proxyFailure {
	if failure, ok := errors.AsType[*proxyFailure](err); ok {
		return failure
	}
	op, ok := errors.AsType[*net.OpError](err)
	if !ok {
		return nil
	}
	switch op.Op {
	case "proxyconnect":
		if isTLSHandshakeError(op.Err) || errors.Is(op.Err, http.ErrSchemeMismatch) {
			return &proxyFailure{problem: problemProxyConfig, cause: err}
		}
	case "socks connect":
		if op.Err == nil {
			break
		}
		// Go exposes these local SOCKS negotiation errors without sentinels.
		// Unknown errors keep the bounded retry policy of other dial failures.
		reason := op.Err.Error()
		switch reason {
		case "no acceptable authentication methods", "username/password authentication failed", "invalid username/password":
			return &proxyFailure{problem: problemProxyAuth, cause: err}
		}
		if strings.HasPrefix(reason, "unsupported authentication method ") {
			return &proxyFailure{problem: problemProxyAuth, cause: err}
		}
		if strings.HasPrefix(reason, "unexpected protocol version ") {
			return &proxyFailure{problem: problemProxyConfig, cause: err}
		}
	default:
		return nil
	}
	return &proxyFailure{problem: problemProxy, cause: err}
}

func environmentProxy(getenv func(string) string) func(*http.Request) (*url.URL, error) {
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
	if err != nil || strings.HasSuffix(proxy.Host, ":") {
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

func (network Network) proxyFor(req *http.Request) (*url.URL, error) {
	if network.proxy == nil {
		return nil, nil
	}
	proxy, err := network.proxy(req)
	if err != nil {
		return nil, &proxyFailure{problem: problemProxyConfig, cause: err}
	}
	if proxy != nil && !validProxy(proxy) {
		return nil, &proxyFailure{problem: problemProxyConfig}
	}
	return proxy, nil
}

func validProxy(proxy *url.URL) bool {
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

// Share the transport's connection pool while binding the selected proxy to
// this request. Re-running a dynamic selector inside RoundTrip could disagree
// with discovery tracing or the public dial policy.
type proxyKey struct{}

type proxyAttempt struct {
	address         *url.URL
	awaitingConnect atomic.Bool
}

// A 407 on an established tunnel is an application response. Only a
// forward proxy can challenge an ordinary request outside CONNECT.
func (attempt *proxyAttempt) forwardsHTTP(target *url.URL) bool {
	return attempt != nil && target.Scheme == "http" &&
		(attempt.address.Scheme == "http" || attempt.address.Scheme == "https")
}

func requestProxy(ctx context.Context) *proxyAttempt {
	attempt, _ := ctx.Value(proxyKey{}).(*proxyAttempt)
	return attempt
}

func selectedProxy(req *http.Request) (*url.URL, error) {
	if attempt := requestProxy(req.Context()); attempt != nil {
		return attempt.address, nil
	}
	return nil, nil
}

func observeProxyConnect(transport *http.Transport) {
	// net/http can return the same untyped I/O error while reading CONNECT
	// or during TLS inside the tunnel. Only the former implicates the proxy.
	getHeader := transport.GetProxyConnectHeader
	transport.GetProxyConnectHeader = func(ctx context.Context, proxy *url.URL, target string) (http.Header, error) {
		if attempt := requestProxy(ctx); attempt != nil {
			attempt.awaitingConnect.Store(true)
		}
		if getHeader != nil {
			return getHeader(ctx, proxy, target)
		}
		return transport.ProxyConnectHeader, nil
	}
	onConnect := transport.OnProxyConnectResponse
	transport.OnProxyConnectResponse = func(ctx context.Context, proxy *url.URL, req *http.Request, res *http.Response) error {
		if attempt := requestProxy(ctx); attempt != nil {
			attempt.awaitingConnect.Store(false)
		}
		// net/http discards the CONNECT status after this hook. Preserve the
		// caller's hook without letting its text replace the status diagnosis.
		status := res.StatusCode
		var err error
		if onConnect != nil {
			err = onConnect(ctx, proxy, req, res)
		}
		if status != http.StatusOK {
			return proxyRejection(status)
		}
		if err != nil {
			return &proxyFailure{problem: problemProxyConfig, cause: err}
		}
		return nil
	}
}
