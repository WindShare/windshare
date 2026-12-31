package proxyroute

import (
	"net/http"
	"net/url"
	"os"
	"sync"
	"time"
)

// The process shares pools across ordinary HTTP and WebSocket users. Pairing
// and community discovery own separate pools for their direct-IP constraints.
var defaultTransport = sync.OnceValue(func() http.RoundTripper {
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return http.DefaultTransport
	}
	return newEnvironment(base.Clone(), os.Getenv)
})

func DefaultTransport() http.RoundTripper { return defaultTransport() }

// RelayClient preserves a host-supplied WebSocket client. A per-request
// timeout here would cut off upgraded connections.
func RelayClient() *http.Client {
	if http.DefaultClient.Transport != nil {
		return http.DefaultClient
	}
	client := *http.DefaultClient
	client.Transport = DefaultTransport()
	return &client
}

type environment struct {
	*Transport
	selectProxy func(*http.Request) (*url.URL, error)
}

func newEnvironment(base *http.Transport, getenv func(string) string) *environment {
	const handshakeBudget = 10 * time.Second
	return &environment{NewTransport(base, handshakeBudget), Selector(getenv)}
}

func (e *environment) RoundTrip(req *http.Request) (*http.Response, error) {
	// A redirect may change both the scheme and NO_PROXY eligibility.
	proxy, err := Select(e.selectProxy, req)
	if err != nil {
		return nil, err
	}
	if proxy == nil && Selected(req) == nil {
		return e.base.RoundTrip(req)
	}
	return e.Transport.RoundTrip(Bind(req, proxy))
}
