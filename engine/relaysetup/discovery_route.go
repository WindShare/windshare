package relaysetup

import (
	"context"
	"net"
	"net/http/httptrace"
	"net/url"
	"strings"
	"sync/atomic"

	"github.com/windshare/windshare/connectivity/publicdial"
	"github.com/windshare/windshare/core/urlhost"
)

type discoveryRoute string

const (
	routeUnknown discoveryRoute = ""
	routePublic  discoveryRoute = "public"
	routeLocal   discoveryRoute = "local"
	routeProxy   discoveryRoute = "proxy"
)

func (route discoveryRoute) valid() bool {
	switch route {
	case routeUnknown, routeLocal, routePublic, routeProxy:
		return true
	}
	return false
}

func loopbackHost(host string) bool {
	return strings.EqualFold(host, "localhost") || net.ParseIP(host).IsLoopback()
}

// A proxy's socket says nothing about the address reached beyond it. Only a
// direct local observation can authorize a DNS name as a same-origin LAN target.
type discoveryTrace struct{ proxy, public, local atomic.Bool }

func (trace *discoveryTrace) observe(ctx context.Context, endpoint *url.URL) context.Context {
	origin, _ := urlhost.Origin(endpoint)
	return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GetConn: func(firstHop string) {
			hop, err := urlhost.Origin(&url.URL{Scheme: endpoint.Scheme, Host: firstHop})
			if err != nil || hop != origin {
				trace.proxy.Store(true)
			}
		},
		GotConn: func(info httptrace.GotConnInfo) {
			if info.Conn == nil {
				return
			}
			addr, ok := info.Conn.RemoteAddr().(*net.TCPAddr)
			if !ok {
				return
			}
			ip := addr.AddrPort().Addr().Unmap()
			switch {
			case (publicdial.Policy{}).Permits(ip):
				trace.public.Store(true)
			case ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast():
				trace.local.Store(true)
			}
		},
	})
}

func (trace *discoveryTrace) route() discoveryRoute {
	switch {
	case trace.proxy.Load():
		return routeProxy
	case trace.public.Load():
		return routePublic
	case trace.local.Load():
		return routeLocal
	default:
		return routeUnknown
	}
}

// Reconnects and deferred revocation apply the original route constraint even
// if the machine has since moved onto a different network.
func (d destination) requiresPublicDial(route discoveryRoute) bool {
	if route == routeProxy || route == routePublic {
		return true
	}
	return !d.loopback && (d.delegated() || route != routeLocal)
}
