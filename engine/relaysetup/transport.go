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

	"github.com/windshare/windshare/connectivity/publicdial"
	"github.com/windshare/windshare/core/diagnostics"
)

// Only a constraint on future connections belongs in a checkpoint. The
// selected proxy and local network may change between pairing attempts.
type addressConstraint string

const (
	userNetwork addressConstraint = ""
	publicOnly  addressConstraint = "public"
)

type requestRoute string

const (
	routeUserNetwork requestRoute = "user_network"
	routeProxy       requestRoute = "proxy"
	routePublicDial  requestRoute = "public_dial"
)

type routedRequest struct {
	req    *http.Request
	client HTTPClient
	route  requestRoute
}

func (deps *Dependencies) initNetwork() {
	if deps.HTTP == nil {
		if deps.Proxy == nil {
			deps.Proxy = http.ProxyFromEnvironment
		}
		transport := http.DefaultTransport.(*http.Transport).Clone()
		transport.Proxy = selectedProxy
		transport.OnProxyConnectResponse = checkProxyConnect
		deps.HTTP = &http.Client{
			Timeout: requestTimeout, Transport: transport,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
	}
	if deps.LookupIP == nil {
		deps.LookupIP = net.DefaultResolver.LookupNetIP
	}
	if deps.PublicHTTP == nil {
		client := (publicdial.Policy{Lookup: deps.LookupIP}).Client()
		client.Timeout = requestTimeout
		deps.PublicHTTP = client
	}
}

func (deps Dependencies) routeRequest(req *http.Request, direct addressConstraint) (routedRequest, error) {
	proxy, err := deps.proxyFor(req)
	if err != nil {
		return routedRequest{}, err
	}
	if proxy != nil {
		ctx := context.WithValue(req.Context(), proxyKey{}, proxy)
		return routedRequest{req: req.WithContext(ctx), client: deps.HTTP, route: routeProxy}, nil
	}
	if direct == publicOnly {
		return routedRequest{req: req, client: deps.PublicHTTP, route: routePublicDial}, nil
	}
	return routedRequest{req: req, client: deps.HTTP, route: routeUserNetwork}, nil
}

func (r routedRequest) withTrace(trace *httptrace.ClientTrace) routedRequest {
	r.req = r.req.WithContext(httptrace.WithClientTrace(r.req.Context(), trace))
	return r
}

// A proxy's socket describes the proxy, never the relay. Only positive
// evidence of a direct public peer tightens later same-origin requests.
func (deps Dependencies) fetchDiscovery(ctx context.Context, endpoint *url.URL, raw *json.RawMessage) (addressConstraint, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return userNetwork, ErrInvalidDestination
	}
	request, err := deps.routeRequest(req, userNetwork)
	if err != nil {
		return userNetwork, err
	}
	if request.route == routeProxy {
		return userNetwork, request.call(raw)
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
	err = request.withTrace(trace).call(raw)
	if public.Load() {
		return publicOnly, err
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
	request, err := run.dependencies.routeRequest(req, d.directConstraint(authority.RelayConstraint))
	switch {
	case err != nil:
		err = &unsentError{err}
	case action == "":
		err = request.startEnrollment(out)
	default:
		err = request.call(out)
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

func (request routedRequest) startEnrollment(out any) error {
	// Only the initial POST can release a fresh checkpoint. Missing trace
	// hooks or a lost response are never evidence of non-delivery.
	var started, connected atomic.Bool
	trace := &httptrace.ClientTrace{
		GetConn: func(string) { started.Store(true) },
		GotConn: func(httptrace.GotConnInfo) { connected.Store(true) },
	}
	err := request.withTrace(trace).call(out)
	if connected.Load() {
		return err
	}
	failure, failed := errors.AsType[*transportError](err)
	_, proxyFailed := errors.AsType[*proxyFailure](err)
	if errors.Is(err, ErrPublicAddress) || (started.Load() && (proxyFailed || (failed && !failure.readingBody))) {
		return &unsentError{err}
	}
	return err
}

type unsentError struct{ error }

func (e *unsentError) Unwrap() error { return e.error }

func definitelyUnsent(err error) bool {
	_, unsent := errors.AsType[*unsentError](err)
	return unsent
}
