package relaysetup

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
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
		return "the proxy requires authentication. Check your proxy credentials"
	case problemProxyConfig:
		return "could not use the configured proxy. Check your proxy settings"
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

func (failure *proxyFailure) temporary() bool {
	switch failure.status {
	case 0:
		// No HTTP response was received. Classify the local cause below.
	case http.StatusRequestTimeout, http.StatusTooManyRequests:
		return true
	case http.StatusNotImplemented, http.StatusHTTPVersionNotSupported, http.StatusNetworkAuthenticationRequired:
		return false
	default:
		return failure.status >= http.StatusInternalServerError
	}
	if failure.problem == problemProxyConfig || isConnectionRefusedError(failure.cause) || isTLSCertificateError(failure.cause) {
		return false
	}
	dns, ok := errors.AsType[*net.DNSError](failure.cause)
	return !ok || !dns.IsNotFound
}

func proxyRejection(status int) *proxyFailure {
	problem := problemProxy
	if status == http.StatusProxyAuthRequired {
		problem = problemProxyAuth
	}
	return &proxyFailure{problem: problem, status: status}
}

// net/http otherwise discards the CONNECT status and returns unstructured,
// proxy-supplied text. The origin has not received a request at this point.
func checkProxyConnect(_ context.Context, _ *url.URL, _ *http.Request, response *http.Response) error {
	if response.StatusCode != http.StatusOK {
		return proxyRejection(response.StatusCode)
	}
	return nil
}

func proxyConnectFailure(err error) *proxyFailure {
	if failure, ok := errors.AsType[*proxyFailure](err); ok {
		return failure
	}
	if op, ok := errors.AsType[*net.OpError](err); ok && op.Op == "proxyconnect" {
		return &proxyFailure{problem: problemProxy, cause: err}
	}
	return nil
}

func (deps Dependencies) proxyFor(req *http.Request) (*url.URL, error) {
	if deps.Proxy == nil {
		return nil, nil
	}
	proxy, err := deps.Proxy(req)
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
