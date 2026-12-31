package proxyroute

import (
	"context"
	"net"
	"net/http"
	"net/url"
	"sync"
	"time"

	"golang.org/x/net/proxy"
)

// The HTTP pool key no longer includes the proxy once SOCKS is implemented
// in DialContext. Keep the active proxy's sockets separate even when a dynamic
// selector changes credentials or switches between SOCKS and direct access.
type socksPool struct {
	timeout time.Duration
	mu      sync.Mutex
	key     string
	active  *http.Transport
}

func (p *socksPool) closeIdle() {
	p.mu.Lock()
	active := p.active
	p.mu.Unlock()
	if active != nil {
		active.CloseIdleConnections()
	}
}

func (p *socksPool) roundTrip(base *http.Transport, addr *url.URL, req *http.Request) (*http.Response, error) {
	tr, err := p.transport(base, addr)
	if err != nil {
		return nil, err
	}
	return tr.RoundTrip(req)
}

func (p *socksPool) transport(base *http.Transport, addr *url.URL) (*http.Transport, error) {
	key := addr.String()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.active != nil && p.key == key {
		return p.active, nil
	}
	dial := base.DialContext
	if dial == nil {
		dial = (&net.Dialer{}).DialContext
	}
	d, err := proxy.FromURL(addr, forwardDialer(dial))
	if err != nil {
		return nil, &Failure{Problem: Configuration, cause: err}
	}
	socks, ok := d.(proxy.ContextDialer)
	if !ok {
		return nil, &Failure{Problem: Configuration}
	}
	tr := base.Clone()
	tr.Proxy = nil
	// A custom TLS dialer would connect directly to the destination.
	tr.DialTLSContext = nil
	tr.DialTLS = nil //nolint:staticcheck // Clear the legacy bypass on injected transports too.
	tr.DialContext = func(ctx context.Context, network, target string) (net.Conn, error) {
		// net/http detaches dials from request cancellation. Bound the whole
		// SOCKS negotiation here, before TLS, pool reuse and long-lived WSS.
		ctx, cancel := context.WithTimeout(ctx, p.timeout)
		defer cancel()
		return socks.DialContext(ctx, network, target)
	}
	if p.active != nil {
		p.active.CloseIdleConnections()
	}
	p.key, p.active = key, tr
	return tr, nil
}

type forwardDialer func(context.Context, string, string) (net.Conn, error)

func (d forwardDialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	return d(ctx, network, address)
}

func (d forwardDialer) Dial(network, address string) (net.Conn, error) {
	return d(context.Background(), network, address)
}
