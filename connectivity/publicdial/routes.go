package publicdial

import (
	"context"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/netip"
	"net/url"
	"sync/atomic"

	"github.com/windshare/windshare/connectivity/networkstate"
	"github.com/windshare/windshare/connectivity/proxyroute"
)

// Routes enables delegated paths only for community HTTPS and WSS.
type Routes struct {
	Policy
	Proxy    func(*http.Request) (*url.URL, error)
	Snapshot func(context.Context) (networkstate.Snapshot, error)
}

type Route string

const (
	DirectPublic  Route = "direct_public"
	BenchmarkDNS  Route = "benchmark_dns"
	ExplicitProxy Route = "explicit_proxy"
)

type Peer struct {
	Route Route
	// Only a direct peer can supply an address for UDP or IP accounting.
	PublicIP netip.Addr
}

func (r Routes) directTransport() *http.Transport {
	t := &http.Transport{
		DialContext:            r.dial,
		MaxIdleConns:           maxIdleConns,
		IdleConnTimeout:        defaultIdleConnTimeout,
		TLSHandshakeTimeout:    defaultTLSHandshakeTimeout,
		MaxResponseHeaderBytes: maxResponseHeaderBytes,
	}
	if r.TLSClientConfig != nil {
		t.TLSClientConfig = r.TLSClientConfig.Clone()
	}
	return t
}

func httpsClient(t http.RoundTripper) *http.Client {
	return &http.Client{Transport: t, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func validHTTPS(req *http.Request) bool {
	return req != nil && req.URL != nil && req.URL.Scheme == "https" && req.URL.Host != "" && req.URL.User == nil && req.URL.Opaque == ""
}

// A user-chosen same-origin console can have a private DNS name. Its direct
// sockets must stay public after public discovery, independent of DNS spelling.
func (p Policy) PublicClient() *http.Client {
	return httpsClient(directHTTPS{Routes{Policy: p}.directTransport()})
}

type directHTTPS struct{ *http.Transport }

func (t directHTTPS) RoundTrip(req *http.Request) (*http.Response, error) {
	if !validHTTPS(req) {
		return nil, ErrAddress
	}
	return t.Transport.RoundTrip(req)
}

// CommunityClient shares the same pools for discovery, descriptor observation,
// WebSocket upgrades and subsequent registration attempts.
type CommunityClient struct {
	routes  Routes
	direct  *http.Transport
	proxied *proxyroute.Transport
}

func (p Policy) CommunityClient() *CommunityClient {
	return Routes{Policy: p}.CommunityClient()
}

func (r Routes) CommunityClient() *CommunityClient {
	c := &CommunityClient{routes: r, direct: r.directTransport()}
	if r.Proxy != nil {
		// A proxy is a user-specified next hop, frequently on loopback.
		base := c.direct.Clone()
		base.DialContext = (&net.Dialer{Timeout: defaultDialTimeout}).DialContext
		c.proxied = proxyroute.NewTransport(base, defaultDialTimeout)
	}
	return c
}

func (c *CommunityClient) HTTPClient() *http.Client                 { return httpsClient(c) }
func (c *CommunityClient) RelayOrigin(raw string) (*url.URL, error) { return c.routes.RelayOrigin(raw) }
func (c *CommunityClient) Permits(ip netip.Addr) bool               { return c.routes.Permits(ip) }

func (c *CommunityClient) RoundTrip(req *http.Request) (*http.Response, error) {
	return c.roundTrip(req, nil)
}

// DoObserved returns the peer of this descriptor response, including on pool
// reuse. A second DNS lookup could identify a different host.
func (c *CommunityClient) DoObserved(req *http.Request) (*http.Response, Peer, error) {
	var peer Peer
	resp, err := c.roundTrip(req, &peer)
	return resp, peer, err
}

func (c *CommunityClient) roundTrip(req *http.Request, peer *Peer) (*http.Response, error) {
	if !validHTTPS(req) {
		return nil, ErrAddress
	}
	// Validate even when a proxy resolves the name or WSS reuses a connection.
	if _, err := c.routes.Origin("https://" + req.URL.Host); err != nil {
		return nil, err
	}
	proxy, err := proxyroute.Select(c.routes.Proxy, req)
	if err != nil {
		return nil, err
	}
	if proxy != nil {
		if peer != nil {
			peer.Route = ExplicitProxy
		}
		return c.proxied.RoundTrip(proxyroute.Bind(req, proxy))
	}
	if peer == nil {
		return c.direct.RoundTrip(req)
	}
	var remote atomic.Pointer[net.TCPAddr]
	trace := &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) {
		addr, _ := info.Conn.RemoteAddr().(*net.TCPAddr)
		remote.Store(addr)
	}}
	resp, err := c.direct.RoundTrip(req.WithContext(httptrace.WithClientTrace(req.Context(), trace)))
	if addr := remote.Load(); addr != nil {
		ip := addr.AddrPort().Addr().Unmap()
		switch {
		case c.routes.Permits(ip):
			*peer = Peer{Route: DirectPublic, PublicIP: ip}
		case c.routes.Snapshot != nil && networkstate.BenchmarkAddress(ip):
			peer.Route = BenchmarkDNS
		}
	}
	return resp, err
}

func (c *CommunityClient) CloseIdleConnections() {
	c.direct.CloseIdleConnections()
	if c.proxied != nil {
		c.proxied.CloseIdleConnections()
	}
}
