package proxyroute

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"sync"
	"sync/atomic"
	"time"
)

// Select evaluates the selector exactly once, before the caller chooses its
// direct-address constraints. Injected selectors need the same validation.
func Select(selector func(*http.Request) (*url.URL, error), req *http.Request) (*url.URL, error) {
	if selector == nil {
		return nil, nil
	}
	proxy, err := selector(req)
	if err != nil || (proxy != nil && !valid(proxy)) {
		return nil, &Failure{Problem: Configuration, cause: err}
	}
	return proxy, nil
}

type proxyKey struct{}

// Bind carries the already selected next hop through http.Client.Do. Repeating
// a dynamic lookup here could invalidate the caller's direct-address decision.
func Bind(req *http.Request, proxy *url.URL) *http.Request {
	return req.WithContext(context.WithValue(req.Context(), proxyKey{}, proxy))
}

func Selected(req *http.Request) *url.URL {
	proxy, _ := req.Context().Value(proxyKey{}).(*url.URL)
	return proxy
}

type Transport struct {
	base  *http.Transport
	socks socksPool
}

// NewTransport takes ownership of base. Unbound requests use its direct dialer.
func NewTransport(base *http.Transport, timeout time.Duration) *Transport {
	base.Proxy = func(req *http.Request) (*url.URL, error) { return Selected(req), nil }
	boundConnect(base, timeout)
	return &Transport{base: base, socks: socksPool{timeout: timeout}}
}

func (t *Transport) CloseIdleConnections() {
	t.base.CloseIdleConnections()
	t.socks.closeIdle()
}

func (t *Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	addr := Selected(req)
	if addr == nil {
		return t.base.RoundTrip(req)
	}
	resp, err := t.throughProxy(req, addr)
	if err != nil {
		if failure := ConnectFailure(err); failure != nil {
			return nil, failure
		}
	}
	return resp, err
}

func (t *Transport) throughProxy(req *http.Request, addr *url.URL) (*http.Response, error) {
	if addr.Scheme == "socks5" || addr.Scheme == "socks5h" {
		return t.socks.roundTrip(t.base, addr, req)
	}
	if req.URL.Scheme == "http" {
		// A 407 inside an established tunnel belongs to the target, not the proxy.
		resp, err := t.base.RoundTrip(req)
		if err == nil && resp.StatusCode == http.StatusProxyAuthRequired {
			_ = resp.Body.Close()
			return nil, Rejection(resp.StatusCode)
		}
		return resp, err
	}
	// A pooled connection can win a race with a pending CONNECT. Do not
	// attribute errors on that established connection to the outstanding dial.
	var state connectState
	ctx := context.WithValue(req.Context(), connectKey{}, &state)
	trace := &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { state.connected.Store(true) }}
	resp, err := t.base.RoundTrip(req.WithContext(httptrace.WithClientTrace(ctx, trace)))
	if err == nil {
		return resp, err
	}
	// The detached dial can finish after cancellation. Only GotConn permits
	// the target request to be sent. Match the actual cause so a late cancel
	// cannot hide an independent proxy rejection or timeout.
	connected := state.connected.Load()
	if errors.Is(ctx.Err(), context.Canceled) && errors.Is(err, context.Cause(ctx)) {
		canceled := &requestCancellation{cause: err}
		if !connected {
			canceled.unsent, _ = ctx.Value(submissionKey{}).(*submissionID)
		}
		return nil, canceled
	}
	if !connected && state.awaiting.Load() {
		return nil, &Failure{Problem: Connection, cause: err}
	}
	return resp, err
}

type connectKey struct{}
type connectState struct {
	awaiting, connected atomic.Bool
	// A pooled socket can win while a dial is still in progress. Match
	// the response to its own dial, even on a transparent HTTP retry.
	pending sync.Map
}

func boundConnect(transport *http.Transport, timeout time.Duration) {
	dial := transport.DialContext
	if dial == nil {
		dial = (&net.Dialer{}).DialContext
	}
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		state, ok := ctx.Value(connectKey{}).(*connectState)
		if !ok {
			return dial(ctx, network, address)
		}
		// net/http detaches pending dials from caller cancellation. Its own
		// CONNECT timeout can exceed the entire discovery budget.
		deadline := time.Now().Add(timeout)
		dialCtx, cancel := context.WithDeadline(ctx, deadline)
		defer cancel()
		conn, err := dial(dialCtx, network, address)
		if err != nil {
			return nil, err
		}
		if err := conn.SetDeadline(deadline); err != nil {
			_ = conn.Close()
			return nil, err
		}
		state.pending.Store(ctx, conn)
		return conn, nil
	}
	// net/http drops the status after this hook. Never forward proxy-provided
	// error text, which can include secrets or misleading status information.
	getHeader := transport.GetProxyConnectHeader
	transport.GetProxyConnectHeader = func(ctx context.Context, proxy *url.URL, target string) (http.Header, error) {
		if state, ok := ctx.Value(connectKey{}).(*connectState); ok {
			state.awaiting.Store(true)
		}
		if getHeader != nil {
			return getHeader(ctx, proxy, target)
		}
		return transport.ProxyConnectHeader, nil
	}
	onConnect := transport.OnProxyConnectResponse
	transport.OnProxyConnectResponse = func(ctx context.Context, proxy *url.URL, req *http.Request, res *http.Response) error {
		if state, ok := ctx.Value(connectKey{}).(*connectState); ok {
			state.awaiting.Store(false)
			if conn, found := state.pending.LoadAndDelete(ctx); found && res.StatusCode == http.StatusOK {
				// Target TLS and long-lived WebSockets have their own lifetimes.
				if err := conn.(net.Conn).SetDeadline(time.Time{}); err != nil {
					return err
				}
			}
		}
		status := res.StatusCode
		var err error
		if onConnect != nil {
			err = onConnect(ctx, proxy, req, res)
		}
		if status != http.StatusOK {
			return Rejection(status)
		}
		if err != nil {
			return &Failure{Problem: Configuration, cause: err}
		}
		return nil
	}
}
