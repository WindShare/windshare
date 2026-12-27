package pionpeer

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"slices"

	"github.com/pion/mdns/v2"
	"golang.org/x/net/dns/dnsmessage"
	"golang.org/x/net/ipv4"
	"golang.org/x/net/ipv6"
)

type hostResolver interface {
	QueryAddr(context.Context, string) (dnsmessage.ResourceHeader, netip.Addr, error)
	Close() error
}

// An empty interface list means "all interfaces" to Pion. A disappearing
// lease must never broaden a browser's multicast query to other networks.
func mdnsInterfaces(endpoints []netip.AddrPort, allowLoopback bool) ([]net.Interface, error) {
	interfaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	allowed := localEndpointFilter(endpoints)
	interfaces = slices.DeleteFunc(interfaces, func(iface net.Interface) bool {
		if iface.Flags&net.FlagUp == 0 || (!allowLoopback && iface.Flags&net.FlagLoopback != 0) {
			return true
		}
		addrs, err := iface.Addrs()
		if err != nil {
			return true
		}
		for _, addr := range addrs {
			if network, ok := addr.(*net.IPNet); ok && allowed(network.IP) {
				return false
			}
		}
		return true
	})
	if len(interfaces) == 0 {
		return nil, errors.New("no leased interface available for mDNS")
	}
	return interfaces, nil
}

func openMDNS(endpoints []netip.AddrPort, allowLoopback bool) (hostResolver, error) {
	interfaces, err := mdnsInterfaces(endpoints, allowLoopback)
	if err != nil {
		return nil, err
	}
	// A host with only one multicast stack can still reach its LAN peers.
	var v4 *ipv4.PacketConn
	var v6 *ipv6.PacketConn
	conn4, err4 := net.ListenUDP("udp4", net.UDPAddrFromAddrPort(netip.MustParseAddrPort(mdns.DefaultAddressIPv4)))
	conn6, err6 := net.ListenUDP("udp6", net.UDPAddrFromAddrPort(netip.MustParseAddrPort(mdns.DefaultAddressIPv6)))
	if err4 != nil && err6 != nil {
		return nil, errors.Join(err4, err6)
	}
	if err4 == nil {
		v4 = ipv4.NewPacketConn(conn4)
	}
	if err6 == nil {
		v6 = ipv6.NewPacketConn(conn6)
	}
	resolver, err := mdns.NewServer(v4, v6,
		mdns.WithInterfaces(interfaces...), mdns.WithIncludeLoopback(allowLoopback),
		mdns.WithRecordTypes(dnsmessage.TypeA, dnsmessage.TypeAAAA), mdns.WithCacheRefresh(false))
	if err != nil {
		if v4 != nil {
			_ = v4.Close()
		}
		if v6 != nil {
			_ = v6.Close()
		}
		return nil, err
	}
	return resolver, nil
}
