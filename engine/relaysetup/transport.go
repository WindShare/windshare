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
)

// Only a constraint on future connections belongs in a checkpoint. The
// selected proxy and local network may change between pairing attempts.
type addressConstraint string

const (
	userNetwork addressConstraint = ""
	publicOnly  addressConstraint = "public"
)

func (deps *Dependencies) initNetwork() {
	if deps.HTTP == nil {
		client := &http.Client{Timeout: requestTimeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		if deps.Proxy == nil {
			deps.Proxy = http.ProxyFromEnvironment
		} else {
			transport := http.DefaultTransport.(*http.Transport).Clone()
			transport.Proxy = deps.Proxy
			client.Transport = transport
		}
		deps.HTTP = client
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

// A proxy's socket describes the proxy, never the relay. Only positive
// evidence of a direct public peer tightens later same-origin requests.
func (deps Dependencies) fetchDiscovery(ctx context.Context, endpoint *url.URL, raw *json.RawMessage) (addressConstraint, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return userNetwork, ErrInvalidDestination
	}
	if deps.Proxy != nil {
		proxy, err := deps.Proxy(req)
		if err != nil {
			return userNetwork, &transportError{method: req.Method, cause: err}
		}
		if proxy != nil {
			return userNetwork, call(deps.HTTP, req, raw)
		}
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
	err = call(deps.HTTP, req.WithContext(httptrace.WithClientTrace(ctx, trace)), raw)
	if public.Load() {
		return publicOnly, err
	}
	return userNetwork, err
}

// Use the same endpoint for preflight and delivery. Proxy exclusions are
// specific to the console, even when discovery used a different route.
func (deps Dependencies) consoleRequest(ctx context.Context, authority claimAuthority, d destination, action string, body io.Reader) (*http.Request, HTTPClient, error) {
	address := strings.TrimRight(authority.ConsoleURL, "/") + "/api/enrollments" + action
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, address, body)
	if err != nil {
		return nil, nil, ErrInvalidDestination
	}
	req.Header.Set("Content-Type", "application/json")
	if !d.requiresPublicDial(authority.RelayConstraint) {
		return req, deps.HTTP, nil
	}
	if deps.Proxy != nil {
		if proxy, err := deps.Proxy(req); err != nil || proxy != nil {
			return nil, nil, ErrConsoleProxy
		}
	}
	return req, deps.PublicHTTP, nil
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
	req, client, err := run.dependencies.consoleRequest(ctx, authority, d, action, bytes.NewReader(encoded))
	if err != nil {
		return &unsentError{err}
	}
	if action != "" {
		return call(client, req, out)
	}

	// Only the initial POST can release a fresh checkpoint. Missing trace
	// hooks or a lost response are never evidence of non-delivery.
	var started, connected atomic.Bool
	trace := &httptrace.ClientTrace{
		GetConn: func(string) { started.Store(true) },
		GotConn: func(httptrace.GotConnInfo) { connected.Store(true) },
	}
	err = call(client, req.WithContext(httptrace.WithClientTrace(ctx, trace)), out)
	if connected.Load() {
		return err
	}
	failure, failed := errors.AsType[*transportError](err)
	if errors.Is(err, ErrPublicAddress) || (started.Load() && failed && !failure.readingBody) {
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
