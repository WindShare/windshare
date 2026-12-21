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
	"sync"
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
	Close() error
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
	client, transport := gatewayHTTP(route.local)
	defer transport.CloseIdleConnections()
	return searchSSDP(ctx, conn, route, client.Do, publish)
}

type descriptionResult struct {
	services []Service
	err      error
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
	var scanErr error
	workers.Go(func() {
		scanErr = scanLocations(work, conn, route.gateway, locations)
		close(locations)
	})
	var pending, fetched, unsupported int
	var failures []error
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
				services, err := route.description(work, location, do)
				results <- descriptionResult{services, err}
			})
		case result := <-results:
			pending--
			switch {
			case result.err != nil:
				failures = append(failures, result.err)
			case len(result.services) == 0:
				unsupported++
			case ctx.Err() == nil && publish(result.services):
				return nil
			}
		}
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
// budget and set of descriptions already fetched.
func scanLocations(ctx context.Context, conn ssdpSocket, gateway netip.Addr, locations chan<- string) error {
	now := time.Now()
	end := now.Add(ssdpWindow)
	if deadline, ok := ctx.Deadline(); ok && deadline.Before(end) {
		end = deadline
	}
	deadlines := []time.Time{end}
	if retry := now.Add(ssdpRetryDelay); retry.Before(end) {
		deadlines = []time.Time{retry, end}
	}
	var buffer [maxSSDPPacket]byte
	seen := make(map[string]bool)
	replies := 0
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
		for time.Now().Before(deadline) && ctx.Err() == nil {
			location, err := readLocation(conn, buffer[:], gateway)
			if err != nil {
				if timeout, ok := errors.AsType[net.Error](err); ok && timeout.Timeout() {
					break
				}
				return err
			}
			replies++
			if location != "" && !seen[location] {
				seen[location] = true
				locations <- location
			}
			if replies == maxDiscoveryReplies || len(seen) == maxDescriptionURLs {
				return nil
			}
		}
	}
	return ctx.Err()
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
		// Description URLs come from the network and can carry private query data.
		if requestErr, ok := errors.AsType[*url.Error](err); ok {
			return nil, requestErr.Err
		}
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("UPnP description HTTP %d: %w", response.StatusCode, r.ErrUnavailable)
	}
	return ParseDescription(response.Body, location, route.gateway, route.egress)
}
