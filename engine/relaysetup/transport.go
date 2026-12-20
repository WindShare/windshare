package relaysetup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/windshare/windshare/connectivity/publicdial"
	"github.com/windshare/windshare/core/diagnostics"
)

// Only a constraint on future connections belongs in a checkpoint. The
// selected proxy and local network may change between pairing attempts.
type addressConstraint string

const (
	userNetwork        addressConstraint = ""
	publicOnDirectDial addressConstraint = "public"
)

type requestRoute string

const (
	routeUserNetwork requestRoute = "user_network"
	routeProxy       requestRoute = "proxy"
	routePublicDial  requestRoute = "public_dial"
)

type httpClient interface {
	Do(*http.Request) (*http.Response, error)
}

// Network owns both the route decision and the transport that executes it.
// Its zero value uses the process proxy configuration.
type Network struct {
	proxy  func(*http.Request) (*url.URL, error)
	client httpClient
	public httpClient
}

type routedRequest struct {
	req    *http.Request
	client httpClient
	route  requestRoute
}

// NewNetwork uses the process proxy configuration for a nil base. An injected
// transport supplies its own selector and connection settings. Pairing owns
// the pool, redirect policy, timeout and CONNECT status handling in both cases.
func NewNetwork(base *http.Transport) Network {
	var transport *http.Transport
	if base == nil {
		// The process-wide RoundTripper may be wrapped by the host.
		const (
			idleTimeout      = 90 * time.Second
			handshakeTimeout = 10 * time.Second
		)
		dialer := &net.Dialer{Timeout: requestTimeout}
		transport = &http.Transport{
			Proxy: http.ProxyFromEnvironment, DialContext: dialer.DialContext,
			ForceAttemptHTTP2: true, IdleConnTimeout: idleTimeout, TLSHandshakeTimeout: handshakeTimeout,
		}
	} else {
		transport = base.Clone()
	}
	network := Network{proxy: transport.Proxy}
	transport.Proxy = selectedProxy
	onConnect := transport.OnProxyConnectResponse
	transport.OnProxyConnectResponse = func(ctx context.Context, proxy *url.URL, req *http.Request, res *http.Response) error {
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
	network.client = &http.Client{
		Timeout: requestTimeout, Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return network
}

func (deps *Dependencies) initNetwork() {
	if deps.LookupIP == nil {
		deps.LookupIP = net.DefaultResolver.LookupNetIP
	}
	if deps.Network.client == nil {
		deps.Network = NewNetwork(nil)
	}
	if deps.Network.public == nil {
		client := (publicdial.Policy{Lookup: deps.LookupIP}).Client()
		client.Timeout = requestTimeout
		deps.Network.public = client
	}
}

func (network Network) routeRequest(req *http.Request, direct addressConstraint) (routedRequest, error) {
	proxy, err := network.proxyFor(req)
	if err != nil {
		return routedRequest{route: routeProxy}, err
	}
	if proxy != nil {
		ctx := context.WithValue(req.Context(), proxyKey{}, proxy)
		return routedRequest{req: req.WithContext(ctx), client: network.client, route: routeProxy}, nil
	}
	if direct == publicOnDirectDial {
		return routedRequest{req: req, client: network.public, route: routePublicDial}, nil
	}
	return routedRequest{req: req, client: network.client, route: routeUserNetwork}, nil
}

func (r routedRequest) withTrace(trace *httptrace.ClientTrace) routedRequest {
	r.req = r.req.WithContext(httptrace.WithClientTrace(r.req.Context(), trace))
	return r
}

// A proxy's socket describes the proxy, never the relay. Only positive
// evidence of a direct public peer tightens later same-origin requests.
func (network Network) fetchDiscovery(ctx context.Context, endpoint *url.URL, raw *json.RawMessage) (addressConstraint, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return userNetwork, ErrInvalidDestination
	}
	request, err := network.routeRequest(req, userNetwork)
	if err != nil {
		return userNetwork, err
	}
	if request.route == routeProxy {
		return userNetwork, request.traceConnection(raw)
	}
	var public atomic.Bool
	trace := &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) {
		if info.Conn == nil {
			return
		}
		if peer, ok := info.Conn.RemoteAddr().(*net.TCPAddr); ok && (publicdial.Policy{}).Permits(peer.AddrPort().Addr()) {
			public.Store(true)
		}
	}}
	err = request.withTrace(trace).exchange(raw)
	if public.Load() {
		return publicOnDirectDial, err
	}
	return userNetwork, err
}

const enrollmentEndpoint = "/api/enrollments"

func (authority claimAuthority) consoleRequest(ctx context.Context, action string, body io.Reader) (*http.Request, error) {
	address := strings.TrimRight(authority.ConsoleURL, "/") + enrollmentEndpoint + action
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, address, body)
	if err != nil {
		return nil, ErrInvalidDestination
	}
	req.Header.Set("Content-Type", "application/json")
	return req, nil
}

// Cancellation and recovery must enforce the same constraints as installation.
func (run *workflow) post(ctx context.Context, authority claimAuthority, action string, body, out any) error {
	d, err := authority.consoleDestination()
	if err != nil {
		return err
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := authority.consoleRequest(ctx, action, bytes.NewReader(encoded))
	if err != nil {
		return &unsentError{err}
	}
	request, err := run.dependencies.Network.routeRequest(req, d.directConstraint(authority.RelayConstraint))
	switch {
	case err != nil:
		err = &unsentError{err}
	case action == "" || request.route == routeProxy:
		err = request.traceConnection(out)
	default:
		err = request.exchange(out)
	}
	run.dependencies.recordConsoleRoute(authority.OperationID, enrollmentEndpoint+action, d.delegated(), request.route, err)
	return err
}

func (deps Dependencies) recordConsoleRoute(operationID, endpoint string, delegated bool, route requestRoute, err error) {
	deps.Log.Info("relay_console_route", "operation_id", operationID, "delegated", delegated, "endpoint", endpoint, "route", route)
	if !deps.Diagnostics.Enabled() {
		return
	}
	// The endpoint is a fixed API path. User-configured URLs and error text
	// can contain credentials and must never enter the desktop trace.
	fields := diagnostics.Fields{
		"operation_id": diagnostics.Text(operationID),
		"endpoint":     diagnostics.Text(endpoint),
		"delegated":    diagnostics.Bool(delegated),
		"route":        diagnostics.Text(string(route)),
		"success":      diagnostics.Bool(err == nil),
	}
	if problem := ConnectionProblemOf(err); problem != "" {
		fields["connection_problem"] = diagnostics.Text(string(problem))
	}
	if proxy, ok := errors.AsType[*proxyFailure](err); ok && proxy.status != 0 {
		fields["proxy_status"] = diagnostics.Int(int64(proxy.status))
	}
	deps.Diagnostics.Emit(diagnostics.New("relay_console_route", fields))
}

func (request routedRequest) traceConnection(out any) error {
	// Only the initial POST consumes unsentError. A missing trace or a lost
	// response must never release its checkpoint.
	var started, connected atomic.Bool
	trace := &httptrace.ClientTrace{
		GetConn: func(string) { started.Store(true) },
		GotConn: func(httptrace.GotConnInfo) { connected.Store(true) },
	}
	err := request.withTrace(trace).exchange(out)
	if err == nil || connected.Load() {
		return err
	}
	if errors.Is(err, ErrPublicAddress) {
		return &unsentError{err}
	}
	if !started.Load() {
		return err
	}
	if _, ok := errors.AsType[*proxyFailure](err); ok {
		return &unsentError{err}
	}
	failure, ok := errors.AsType[*transportError](err)
	if !ok || failure.readingBody {
		return err
	}
	// A broken CONNECT reply can fail before net/http calls the response
	// hook. Bound retries even when no HTTP status could be parsed.
	if request.route == routeProxy && !isTLSCertificateError(err) && !isTLSHandshakeError(err) && !errors.Is(err, http.ErrSchemeMismatch) {
		err = &proxyFailure{problem: problemProxy, cause: failure.cause}
	}
	return &unsentError{err}
}

type unsentError struct{ error }

func (e *unsentError) Unwrap() error { return e.error }

func definitelyUnsent(err error) bool {
	_, unsent := errors.AsType[*unsentError](err)
	return unsent
}
