package gateway

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"time"

	r "github.com/windshare/windshare/connectivity/reachability"
)

const (
	ssdpAddress         = "239.255.255.250:1900"
	ssdpSearch          = "M-SEARCH * HTTP/1.1\r\nHOST: " + ssdpAddress + "\r\nMAN: \"ssdp:discover\"\r\nMX: 1\r\nST: urn:schemas-upnp-org:device:InternetGatewayDevice:"
	ssdpWindow          = time.Second
	ssdpRetryDelay      = 250 * time.Millisecond
	maxDiscoveryReplies = 16
	maxDescriptionURLs  = 3
	maxSSDPPacket       = 4096
)

type ssdpSocket interface {
	SetDeadline(time.Time) error
	WriteToUDPAddrPort([]byte, netip.AddrPort) (int, error)
	ReadFromUDPAddrPort([]byte) (int, netip.AddrPort, error)
}

func discoverUPnP(ctx context.Context, route upnpRoute, publish func([]Service) bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !route.local.Is4() || !route.gateway.Is4() {
		return r.ErrUnavailable
	}
	conn, err := net.ListenUDP("udp4", net.UDPAddrFromAddrPort(netip.AddrPortFrom(route.local, 0)))
	if err != nil {
		return err
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer func() {
		if stop() {
			_ = conn.Close()
		}
	}()
	client, transport := gatewayHTTP(route.local)
	defer transport.CloseIdleConnections()
	return searchSSDP(ctx, conn, route, client.Do, publish)
}

// Both targets and the one retransmission share the same MX window, reply
// budget and set of descriptions already fetched.
func searchSSDP(ctx context.Context, conn ssdpSocket, route upnpRoute, do HTTPDo, publish func([]Service) bool) error {
	now := time.Now()
	end := now.Add(ssdpWindow)
	if deadline, ok := ctx.Deadline(); ok && deadline.Before(end) {
		end = deadline
	}
	scan := ssdpScan{route: route, do: do, publish: publish, seen: make(map[string]bool), last: r.ErrUnavailable}
	deadlines := []time.Time{end}
	if retry := now.Add(ssdpRetryDelay); retry.Before(end) {
		deadlines = []time.Time{retry, end}
	}
	for _, deadline := range deadlines {
		if !time.Now().Before(end) {
			break
		}
		if err := conn.SetDeadline(deadline); err != nil {
			return err
		}
		if err := sendSSDPSearch(ctx, conn); err != nil {
			return err
		}
		if done, err := scan.receive(ctx, conn, deadline); done {
			return err
		}
	}
	return cmp.Or(ctx.Err(), scan.last)
}

type ssdpScan struct {
	route   upnpRoute
	do      HTTPDo
	publish func([]Service) bool
	buffer  [maxSSDPPacket]byte
	seen    map[string]bool
	replies int
	last    error
}

func (s *ssdpScan) receive(ctx context.Context, conn ssdpSocket, deadline time.Time) (bool, error) {
	for time.Now().Before(deadline) && ctx.Err() == nil {
		location, err := readLocation(conn, s.buffer[:], s.route.gateway)
		if err != nil {
			if timeout, ok := errors.AsType[net.Error](err); ok && timeout.Timeout() {
				break
			}
			return true, cmp.Or(ctx.Err(), err)
		}
		s.replies++
		if location != "" && !s.seen[location] {
			s.seen[location] = true
			services, err := s.route.description(ctx, location, s.do)
			if err != nil {
				s.last = err
			} else if len(services) > 0 && s.publish(services) {
				return true, nil
			}
		}
		if s.replies == maxDiscoveryReplies || len(s.seen) == maxDescriptionURLs {
			return true, cmp.Or(ctx.Err(), s.last)
		}
	}
	return false, nil
}

func sendSSDPSearch(ctx context.Context, conn ssdpSocket) error {
	target := netip.MustParseAddrPort(ssdpAddress)
	var last error
	sent := false
	for _, version := range []string{"1", "2"} {
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, err := conn.WriteToUDPAddrPort([]byte(ssdpSearch+version+"\r\n\r\n"), target); err != nil {
			last = err
		} else {
			sent = true
		}
	}
	if sent {
		return nil
	}
	return last
}

func readLocation(conn ssdpSocket, buffer []byte, gateway netip.Addr) (string, error) {
	n, source, err := conn.ReadFromUDPAddrPort(buffer)
	if err != nil || source.Addr().Unmap() != gateway.Unmap() {
		return "", err
	}
	response, err := http.ReadResponse(bufio.NewReader(bytes.NewReader(buffer[:n])), nil)
	if err != nil {
		return "", nil
	}
	defer response.Body.Close()
	location := response.Header.Get("Location")
	if response.StatusCode != http.StatusOK || !validControlURL(location, gateway) {
		return "", nil
	}
	return location, nil
}

func (route upnpRoute) description(ctx context.Context, location string, do HTTPDo) ([]Service, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, location, nil)
	if err != nil {
		return nil, err
	}
	response, err := do(req)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, r.ErrUnavailable
	}
	return ParseDescription(response.Body, location, route.gateway, route.egress)
}
