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
	"net/url"

	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	r "github.com/windshare/windshare/connectivity/reachability"
	"golang.org/x/net/ipv6"
)

const (
	ssdpIPv4               = "239.255.255.250:1900"
	ssdpIPv6               = "[FF02::C]:1900"
	ssdpSearch             = "M-SEARCH * HTTP/1.1\r\nHOST: %s\r\nMAN: \"ssdp:discover\"\r\nMX: 1\r\nST: urn:schemas-upnp-org:device:InternetGatewayDevice:"
	ssdpWindow             = time.Second
	ssdpRetryDelay         = 250 * time.Millisecond
	maxDiscoveryReplies    = 16
	maxDescriptionURLs     = 3
	maxSSDPPacket          = 4096
	maxTracedLocationBytes = 256
)

type ssdpSocket interface {
	Close() error
	SetDeadline(time.Time) error
	WriteToUDPAddrPort([]byte, netip.AddrPort) (int, error)
	ReadFromUDPAddrPort([]byte) (int, netip.AddrPort, error)
}

func discoverUPnP(ctx context.Context, route upnpRoute, publish func([]Service) bool, observe func(r.Event)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	conn, err := route.listen()
	if err != nil {
		return err
	}
	client, transport := gatewayHTTP(route.local, route.gateway)
	defer transport.CloseIdleConnections()
	return searchSSDP(ctx, conn, route, client.Do, publish, observe)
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
	resolvedDescription
	err error
}

type descriptionReport struct {
	fetched, failed, unsupported int
	cause                        error
}

func (d *descriptionReport) Error() string {
	return fmt.Sprintf("UPnP discovery (descriptions=%d failed=%d unsupported=%d): %v", d.fetched, d.failed, d.unsupported, d.cause)
}
func (d *descriptionReport) Unwrap() error { return d.cause }

// A slow description must not block receiving another IGD's reply or
// retransmitting within MX. Each distinct location starts at most one GET.
// Only this goroutine publishes, so consumers observe whole descriptions.
func searchSSDP(ctx context.Context, conn ssdpSocket, route upnpRoute, do HTTPDo, publish func([]Service) bool, observe func(r.Event)) error {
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
	var scanErr error
	workers.Go(func() {
		scanCompleted, scanErr = scanLocations(work, conn, route, locations, observe)
		close(locations)
	})
	var pending, fetched, unsupported int
	var failures []error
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
			fetched++
			workers.Go(func() {
				description, err := route.description(work, location, do)
				results <- descriptionResult{description, err}
			})
		case result := <-results:
			pending--
			if observe != nil && ctx.Err() == nil {
				route.observeDescription(result.resolvedDescription, observe)
			}
			switch {
			case result.err != nil:
				failures = append(failures, result.err)
			case len(result.services) == 0:
				unsupported++
			case ctx.Err() == nil:
				matched = matched || route.hasMatch(result.services)
				if publish(result.services) {
					return nil
				}
			}
		}
	}
	if ctx.Err() == nil && len(failures) == 0 && scanErr == nil && scanCompleted && !matched {
		return errDiscoveryEmpty
	}
	if ctx.Err() != nil || fetched == 0 {
		return cmp.Or(ctx.Err(), scanErr, r.ErrUnavailable)
	}
	// Concurrent completions have no meaningful last error. Preserve all
	// bounded failures so a later 404 cannot obscure an invalid description.
	cause := cmp.Or(errors.Join(failures...), scanErr, r.ErrUnavailable)
	return &descriptionReport{fetched: fetched, failed: len(failures), unsupported: unsupported, cause: cause}
}

// Both targets and the one retransmission share the same MX window, reply
// budget and set of descriptions already fetched. The boolean reports whether
// discovery ran the full window (including retransmission) without truncation
// or partial send failure so callers only cool down clean empty scans.
func scanLocations(ctx context.Context, conn ssdpSocket, route upnpRoute, locations chan<- string, observe func(r.Event)) (bool, error) {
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
	scan := ssdpScan{route: route, conn: conn, locations: locations, observe: observe, seen: make(map[string]bool)}
	allSent := true
	rounds := 0
	for _, deadline := range deadlines {
		if !time.Now().Before(end) {
			break
		}
		if err := conn.SetDeadline(deadline); err != nil {
			return false, err
		}
		completeSend, err := sendSSDPSearch(ctx, conn, route.gateway)
		if err != nil {
			return false, err
		}
		rounds++
		allSent = allSent && completeSend
		capped, err := scan.readUntil(ctx, deadline)
		if err != nil || capped {
			return false, err
		}
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	return fullWindow && allSent && rounds == len(deadlines), nil
}

type ssdpScan struct {
	route     upnpRoute
	conn      ssdpSocket
	locations chan<- string
	observe   func(r.Event)
	buffer    [maxSSDPPacket]byte
	seen      map[string]bool
	rejected  map[string]struct{}
	replies   int
}

func (s *ssdpScan) readUntil(ctx context.Context, deadline time.Time) (capped bool, err error) {
	for time.Now().Before(deadline) && ctx.Err() == nil {
		location, badLocation, err := readLocation(s.conn, s.buffer[:], s.route.gateway)
		if err != nil {
			if timeout, ok := errors.AsType[net.Error](err); ok && timeout.Timeout() {
				return false, nil
			}
			return false, err
		}
		s.replies++
		s.observeRejected(ctx, badLocation)
		if location != "" && !s.seen[location] {
			s.seen[location] = true
			s.locations <- location
		}
		if s.replies == maxDiscoveryReplies || len(s.seen) == maxDescriptionURLs {
			return true, nil
		}
	}
	return false, nil
}

func (s *ssdpScan) observeRejected(ctx context.Context, raw string) {
	if raw == "" || s.observe == nil || ctx.Err() != nil {
		return
	}
	traced := truncateTracedLocation(raw)
	if s.rejected == nil {
		s.rejected = make(map[string]struct{})
	}
	if _, dup := s.rejected[traced]; dup {
		return
	}
	s.rejected[traced] = struct{}{}
	s.observe(s.route.event("upnp-location-rejected", fmt.Errorf("%w: %q", r.ErrInvalidResponse, traced)))
}

// A scan can serve several endpoints. Attribute its decisions to the route
// without copying paths or private query data from the description.
func (route upnpRoute) event(kind string, err error) r.Event {
	return r.Event{
		Kind:      kind,
		Endpoint:  r.Endpoint{Generation: route.generation, Egress: route.egress},
		GatewayID: route.gateway.String(),
		Error:     err,
	}
}

func (route upnpRoute) observeDescription(doc resolvedDescription, observe func(r.Event)) {
	switch doc.base {
	case baseSelected:
		observe(route.event("upnp-urlbase-selected", nil))
	case baseEmpty:
		observe(route.event("upnp-urlbase-empty", nil))
	case baseMalformed:
		observe(route.event("upnp-urlbase-fallback", fmt.Errorf("%w: duplicate or nested URLBase", r.ErrInvalidResponse)))
	case baseRejected:
		observe(route.event("upnp-urlbase-fallback", fmt.Errorf("%w: unusable gateway URLBase", r.ErrInvalidResponse)))
	}
	if doc.rejected > 0 {
		observe(route.event("upnp-services-skipped", fmt.Errorf("%w: rejected=%d usable=%d", r.ErrInvalidResponse, doc.rejected, len(doc.services))))
	}
}

func truncateTracedLocation(raw string) string {
	if len(raw) <= maxTracedLocationBytes {
		return raw
	}
	cut := maxTracedLocationBytes
	for cut > 0 && maxTracedLocationBytes-cut < utf8.UTFMax && !utf8.RuneStart(raw[cut]) {
		cut--
	}
	return raw[:cut] + "..."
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

func readLocation(conn ssdpSocket, buffer []byte, gateway netip.Addr) (location, rejected string, err error) {
	n, source, err := conn.ReadFromUDPAddrPort(buffer)
	if err != nil || !sameGateway(source.Addr().Unmap(), gateway.Unmap()) {
		return "", "", err
	}
	response, err := http.ReadResponse(bufio.NewReader(bytes.NewReader(buffer[:n])), nil)
	if err != nil {
		return "", "", nil
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return "", "", nil
	}
	location = response.Header.Get("Location")
	if strings.TrimSpace(location) == "" {
		return "", "", nil
	}
	if !validControlURL(location, gateway) {
		return "", location, nil
	}
	return location, "", nil
}

func (route upnpRoute) description(ctx context.Context, location string, do HTTPDo) (resolvedDescription, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, location, nil)
	if err != nil {
		return resolvedDescription{}, err
	}
	response, err := do(req)
	if err != nil {
		// Description URLs come from the network and can carry private query data.
		if requestErr, ok := errors.AsType[*url.Error](err); ok {
			return resolvedDescription{}, requestErr.Err
		}
		return resolvedDescription{}, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return resolvedDescription{}, fmt.Errorf("UPnP description HTTP %d: %w", response.StatusCode, r.ErrUnavailable)
	}
	doc, err := resolveDescription(response.Body, location, route.gateway, route.egress)
	// A surviving IPv6 declaration cannot turn a broken IPv4 mapping into
	// a clean empty IPv4 scan (or vice versa) and suppress rediscovery.
	if err == nil && doc.rejected > 0 && !route.hasMatch(doc.services) {
		return doc, r.ErrInvalidResponse
	}
	return doc, err
}
