package upnp

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"sync"
	"time"

	r "github.com/windshare/windshare/connectivity/reachability"
	"golang.org/x/net/ipv6"
)

const (
	ssdpIPv4            = "239.255.255.250:1900"
	ssdpIPv6            = "[FF02::C]:1900"
	ssdpSearch          = "M-SEARCH * HTTP/1.1\r\nHOST: %s\r\nMAN: \"ssdp:discover\"\r\nMX: 1\r\nST: urn:schemas-upnp-org:device:InternetGatewayDevice:"
	ssdpWindow          = time.Second
	ssdpRetryDelay      = 250 * time.Millisecond
	maxDiscoveryReplies = 16
	maxDescriptionURLs  = 3
	maxSSDPPacket       = 4096
)

type ssdpSocket interface {
	Close() error
	SetDeadline(time.Time) error
	WriteToUDPAddrPort([]byte, netip.AddrPort) (int, error)
	ReadFromUDPAddrPort([]byte) (int, netip.AddrPort, error)
}

func discoverUPnP(ctx context.Context, route upnpRoute, publish func([]Service) bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	conn, err := route.listen()
	if err != nil {
		return err
	}
	client, transport := gatewayHTTP(route.local, route.gateway)
	defer transport.CloseIdleConnections()
	return searchSSDP(ctx, conn, route, client.Do, publish)
}

func ipv6DiscoveryInterface(egress string, local, gateway netip.Addr) (int, bool) {
	index, err := strconv.Atoi(egress)
	if err != nil || index <= 0 || strconv.Itoa(index) != egress ||
		!gateway.Is6() || !gateway.IsLinkLocalUnicast() ||
		!local.Is6() || !local.IsLinkLocalUnicast() ||
		local.Zone() != egress || gateway.Zone() != egress {
		return 0, false
	}
	return index, true
}

func (route upnpRoute) listen() (*net.UDPConn, error) {
	addr := net.UDPAddrFromAddrPort(netip.AddrPortFrom(route.local, 0))
	if route.gateway.Is4() && route.local.Is4() {
		return net.ListenUDP("udp4", addr)
	}
	index, ok := ipv6DiscoveryInterface(route.egress, route.local, route.gateway)
	if !ok {
		return nil, r.ErrUnavailable
	}
	conn, err := net.ListenUDP("udp6", addr)
	if err != nil {
		return nil, err
	}
	// The bind chooses the source, while IPV6_MULTICAST_IF selects the link.
	if err = ipv6.NewPacketConn(conn).SetMulticastInterface(&net.Interface{Index: index}); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

type descriptionResult struct {
	services []Service
	err      error
}

// A slow description must not block receiving another IGD's reply or
// retransmitting within MX. Each distinct location starts at most one GET.
// Only this goroutine publishes, so consumers observe whole descriptions.
func searchSSDP(ctx context.Context, conn ssdpSocket, route upnpRoute, do HTTPDo, publish func([]Service) bool) error {
	work, cancel := context.WithCancel(ctx)
	var workers sync.WaitGroup
	stop := context.AfterFunc(work, func() { _ = conn.Close() })
	defer func() {
		if stop() {
			_ = conn.Close()
		}
		cancel()
		workers.Wait()
	}()

	// Each channel fits the entire scan, including late completions after
	// the consumer has selected a service and stopped reading.
	locations := make(chan string, maxDescriptionURLs)
	results := make(chan descriptionResult, maxDescriptionURLs)
	var scanCompleted bool
	var scanErr, last error
	workers.Go(func() {
		scanCompleted, scanErr = scanLocations(work, conn, route.gateway, locations)
		close(locations)
	})
	pending := 0
	matched := false
	for locations != nil || pending > 0 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case location, ok := <-locations:
			if !ok {
				locations = nil
				continue
			}
			pending++
			workers.Go(func() {
				services, err := route.description(work, location, do)
				results <- descriptionResult{services, err}
			})
		case result := <-results:
			pending--
			if result.err != nil {
				last = result.err
			} else if len(result.services) != 0 && ctx.Err() == nil {
				if route.hasMatch(result.services) {
					matched = true
				}
				if publish(result.services) {
					return nil
				}
			}
		}
	}
	if ctx.Err() == nil && last == nil && scanErr == nil && scanCompleted && !matched {
		return errDiscoveryEmpty
	}
	return cmp.Or(ctx.Err(), last, scanErr, r.ErrUnavailable)
}

// Both targets and the one retransmission share the same MX window, reply
// budget and set of descriptions already fetched. The boolean reports whether
// discovery ran the full window (including retransmission) without truncation
// or partial send failure so callers only cool down clean empty scans.
func scanLocations(ctx context.Context, conn ssdpSocket, gateway netip.Addr, locations chan<- string) (bool, error) {
	now := time.Now()
	end := now.Add(ssdpWindow)
	fullWindow := true
	if deadline, ok := ctx.Deadline(); ok && deadline.Before(end) {
		end = deadline
		fullWindow = false
	}
	deadlines := []time.Time{end}
	if retry := now.Add(ssdpRetryDelay); retry.Before(end) {
		deadlines = []time.Time{retry, end}
	}
	var buffer [maxSSDPPacket]byte
	seen := make(map[string]bool)
	replies := 0
	allSent := true
	rounds := 0
	for _, deadline := range deadlines {
		if !time.Now().Before(end) {
			break
		}
		if err := conn.SetDeadline(deadline); err != nil {
			return false, err
		}
		completeSend, err := sendSSDPSearch(ctx, conn, gateway)
		if err != nil {
			return false, err
		}
		rounds++
		if !completeSend {
			allSent = false
		}
		for time.Now().Before(deadline) && ctx.Err() == nil {
			location, err := readLocation(conn, buffer[:], gateway)
			if err != nil {
				if timeout, ok := errors.AsType[net.Error](err); ok && timeout.Timeout() {
					break
				}
				return false, err
			}
			replies++
			if location != "" && !seen[location] {
				seen[location] = true
				locations <- location
			}
			if replies == maxDiscoveryReplies || len(seen) == maxDescriptionURLs {
				return false, nil
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	return fullWindow && allSent && rounds == len(deadlines), nil
}

func sendSSDPSearch(ctx context.Context, conn ssdpSocket, gateway netip.Addr) (bool, error) {
	host := ssdpIPv4
	if gateway.Is6() {
		host = ssdpIPv6
	}
	target := netip.MustParseAddrPort(host)
	target = netip.AddrPortFrom(target.Addr().WithZone(gateway.Zone()), target.Port())
	search := fmt.Sprintf(ssdpSearch, host)
	var last error
	sent := 0
	versions := []string{"1", "2"}
	for _, version := range versions {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if _, err := conn.WriteToUDPAddrPort([]byte(search+version+"\r\n\r\n"), target); err != nil {
			last = err
		} else {
			sent++
		}
	}
	if sent > 0 {
		return sent == len(versions), nil
	}
	return false, last
}

// Go may render the received scope ID as an interface name. An unscoped
// datagram cannot establish which link answered a multicast search.
func sameGateway(source, gateway netip.Addr) bool {
	if source == gateway {
		return !gateway.Is6() || gateway.Zone() != ""
	}
	if !gateway.Is6() || source.Zone() == "" || source.WithZone("") != gateway.WithZone("") {
		return false
	}
	if _, err := strconv.Atoi(source.Zone()); err == nil {
		return false
	}
	iface, err := net.InterfaceByName(source.Zone())
	return err == nil && strconv.Itoa(iface.Index) == gateway.Zone()
}

func readLocation(conn ssdpSocket, buffer []byte, gateway netip.Addr) (string, error) {
	n, source, err := conn.ReadFromUDPAddrPort(buffer)
	if err != nil || !sameGateway(source.Addr().Unmap(), gateway.Unmap()) {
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
		return nil, fmt.Errorf("%w: UPnP description HTTP %d", r.ErrUnavailable, response.StatusCode)
	}
	return ParseDescription(response.Body, location, route.gateway, route.egress)
}
