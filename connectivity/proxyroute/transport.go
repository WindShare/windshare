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
	if err == nil {
		return resp, nil
	}
	// ConnectFailure can strip the wrapper identifying another request's
	// failure. Match the cause first so a late cancel cannot hide a real rejection.
	if ctx := req.Context(); errors.Is(ctx.Err(), context.Canceled) {
		if cause := context.Cause(ctx); errors.Is(err, cause) {
			return nil, &requestCancellation{cause: cause}
		}
	}
	if failure := ConnectFailure(err); failure != nil {
		return nil, failure
	}
	return nil, err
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
	var state connectState
	ctx := context.WithValue(req.Context(), connectKey{}, &state)
	resp, err := t.base.RoundTrip(req.WithContext(httptrace.WithClientTrace(ctx, state.trace())))
	if err != nil && state.awaitingResponse() {
		return nil, &Failure{Problem: Connection, cause: err}
	}
	return resp, err
}

type connectKey struct{}
type connectState struct {
	current atomic.Pointer[connectAttempt]
	pending sync.Map // dial context -> pendingConnect
}

type connectAttempt struct{ awaiting atomic.Bool }

type pendingConnect struct {
	conn    net.Conn
	attempt *connectAttempt
}

// A pooled connection can win a race with CONNECT and then fail on
// first use. Only the retry's own handshake can explain its timeout.
func (state *connectState) trace() *httptrace.ClientTrace {
	return &httptrace.ClientTrace{
		GetConn: func(string) { state.current.Store(&connectAttempt{}) },
		GotConn: func(httptrace.GotConnInfo) { state.current.Store(nil) },
	}
}

func (state *connectState) awaitingResponse() bool {
	attempt := state.current.Load()
	return attempt != nil && attempt.awaiting.Load()
}

func (state *connectState) beginHandshake(ctx context.Context) {
	// Custom TLS dialers bypass DialContext for HTTPS proxies. Pin the
	// attempt here at the latest, before a late reply can race a retry.
	entry, _ := state.pending.LoadOrStore(ctx, pendingConnect{attempt: state.current.Load()})
	if attempt := entry.(pendingConnect).attempt; attempt != nil {
		attempt.awaiting.Store(true)
	}
}

func (state *connectState) finishHandshake(ctx context.Context, status int) error {
	entry, ok := state.pending.LoadAndDelete(ctx)
	if !ok {
		return nil
	}
	dial := entry.(pendingConnect)
	if dial.attempt != nil {
		dial.attempt.awaiting.Store(false)
	}
	if status == http.StatusOK && dial.conn != nil {
		// Target TLS and long-lived WebSockets have their own lifetimes.
		return dial.conn.SetDeadline(time.Time{})
	}
	return nil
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
		attempt := state.current.Load()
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
		state.pending.Store(ctx, pendingConnect{conn, attempt})
		return conn, nil
	}
	// net/http drops the status after this hook. Never forward proxy-provided
	// error text, which can include secrets or misleading status information.
	getHeader := transport.GetProxyConnectHeader
	transport.GetProxyConnectHeader = func(ctx context.Context, proxy *url.URL, target string) (http.Header, error) {
		if state, ok := ctx.Value(connectKey{}).(*connectState); ok {
			state.beginHandshake(ctx)
		}
		if getHeader != nil {
			return getHeader(ctx, proxy, target)
		}
		return transport.ProxyConnectHeader, nil
	}
	onConnect := transport.OnProxyConnectResponse
	transport.OnProxyConnectResponse = func(ctx context.Context, proxy *url.URL, req *http.Request, res *http.Response) error {
		if state, ok := ctx.Value(connectKey{}).(*connectState); ok {
			if err := state.finishHandshake(ctx, res.StatusCode); err != nil {
				return err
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
