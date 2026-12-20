package relaysetup

import (
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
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

// Only the transport can distinguish the proxy handshake from an origin
// failure. A TLS failure after CONNECT belongs to the console.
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
		// Go exposes these local SOCKS negotiation errors without sentinels.
		// Unknown errors keep the bounded retry policy of other dial failures.
		switch op.Err.Error() {
		case "no acceptable authentication methods", "username/password authentication failed", "invalid username/password":
			return &proxyFailure{problem: problemProxyAuth, cause: err}
		}
		if strings.HasPrefix(op.Err.Error(), "unsupported authentication method ") {
			return &proxyFailure{problem: problemProxyAuth, cause: err}
		}
	default:
		return nil
	}
	return &proxyFailure{problem: problemProxy, cause: err}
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

func selectedProxy(req *http.Request) (*url.URL, error) {
	proxy, _ := req.Context().Value(proxyKey{}).(*url.URL)
	return proxy, nil
}
