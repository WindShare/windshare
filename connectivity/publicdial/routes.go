package publicdial

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/netip"
	"net/url"
	"sync/atomic"

	"github.com/windshare/windshare/connectivity/networkstate"
	"github.com/windshare/windshare/connectivity/proxyenv"
)

// Routes enables explicitly delegated network paths for community HTTPS and
// WSS. The embedded policy still governs literals and public IP evidence.
type Routes struct {
	Policy
	Proxy    func(*http.Request) (*url.URL, error)
	Snapshot func(context.Context) (networkstate.Snapshot, error)
}

type Route string

const (
	Direct Route = "direct"
	Tunnel Route = "tunnel"
	Proxy  Route = "proxy"
)

var ErrProxy = errors.New("community proxy configuration is invalid")

type Peer struct {
	Route Route
	// Only a direct peer can supply an address for UDP or IP accounting.
	PublicIP netip.Addr
}

// Client keeps strict callers (including pairing's public direct route)
// independent of the process environment.
func (p Policy) Client() *http.Client {
	return Routes{Policy: p}.Client()
}

func (r Routes) Client() *http.Client {
	direct := &http.Transport{
		DialContext:            r.dial,
		MaxIdleConns:           maxIdleConns,
		IdleConnTimeout:        defaultIdleConnTimeout,
		TLSHandshakeTimeout:    defaultTLSHandshakeTimeout,
		MaxResponseHeaderBytes: maxResponseHeaderBytes,
	}
	if r.TLSClientConfig != nil {
		direct.TLSClientConfig = r.TLSClientConfig.Clone()
	}
	t := &httpsTransport{routes: r, direct: direct}
	if r.Proxy != nil {
		// A proxy is a user-specified next hop, frequently on loopback.
		// Isolate its sockets from the public dialer and its connection pool.
		t.proxied = direct.Clone()
		t.proxied.DialContext = (&net.Dialer{Timeout: defaultDialTimeout}).DialContext
		t.proxied.Proxy = selectedProxy
	}
	return &http.Client{
		Transport: t,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

type httpsTransport struct {
	routes          Routes
	direct, proxied *http.Transport
}

type proxyKey struct{}

func selectedProxy(req *http.Request) (*url.URL, error) {
	proxy, ok := req.Context().Value(proxyKey{}).(*url.URL)
	if !ok || proxy == nil {
		return nil, ErrProxy
	}
	return proxy, nil
}

type observationKey struct{}

// DoObserved reports the connection actually used for the live descriptor,
// including on pool reuse. A second lookup could identify a different host.
func DoObserved(client *http.Client, req *http.Request) (*http.Response, Peer, error) {
	var peer Peer
	ctx := context.WithValue(req.Context(), observationKey{}, &peer)
	resp, err := client.Do(req.WithContext(ctx))
	return resp, peer, err
}

func (t *httpsTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req == nil || req.URL == nil || req.URL.Scheme != "https" || req.URL.User != nil || req.URL.Opaque != "" {
		return nil, ErrAddress
	}
	// Check the authority before either transport, including WSS reconnects
	// whose routing query is deliberately outside the discovery origin.
	if _, err := t.routes.Origin("https://" + req.URL.Host); err != nil {
		return nil, err
	}
	peer, _ := req.Context().Value(observationKey{}).(*Peer)
	if t.proxied != nil {
		proxy, err := t.routes.Proxy(req)
		if err != nil || (proxy != nil && !proxyenv.Valid(proxy)) {
			return nil, ErrProxy
		}
		if proxy != nil {
			if peer != nil {
				peer.Route = Proxy
			}
			ctx := context.WithValue(req.Context(), proxyKey{}, proxy)
			return t.proxied.RoundTrip(req.WithContext(ctx))
		}
	}
	if peer == nil {
		return t.direct.RoundTrip(req)
	}
	var remote atomic.Pointer[net.TCPAddr]
	trace := &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) {
		addr, _ := info.Conn.RemoteAddr().(*net.TCPAddr)
		remote.Store(addr)
	}}
	resp, err := t.direct.RoundTrip(req.WithContext(httptrace.WithClientTrace(req.Context(), trace)))
	if addr := remote.Load(); addr != nil {
		ip := addr.AddrPort().Addr().Unmap()
		switch {
		case t.routes.Permits(ip):
			*peer = Peer{Route: Direct, PublicIP: ip}
		case t.routes.Snapshot != nil && networkstate.BenchmarkAddress(ip):
			peer.Route = Tunnel
		}
	}
	return resp, err
}

func (t *httpsTransport) CloseIdleConnections() {
	t.direct.CloseIdleConnections()
	if t.proxied != nil {
		t.proxied.CloseIdleConnections()
	}
}
