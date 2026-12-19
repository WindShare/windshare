package networkdoctor

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/windshare/windshare/connectivity/hoststun"
	"github.com/windshare/windshare/connectivity/iceconfig"
	"github.com/windshare/windshare/connectivity/icepolicy"
	"github.com/windshare/windshare/connectivity/socketauthority"
	"github.com/windshare/windshare/transport/relayv2"
)

func (p probePlan) run(ctx context.Context, addresses []Address) []Check {
	ctx, cancel := context.WithTimeout(ctx, hoststun.Timeout+time.Second)
	defer cancel()
	// Keep output stable regardless of which service replies first. Both lists
	// are bounded by the same admission limits as the initial transfer wave.
	relays := make([]Check, len(p.relays))
	var wg sync.WaitGroup
	for i, candidate := range p.relays {
		wg.Go(func() { relays[i] = probeRelay(ctx, candidate.URL) })
	}
	results := p.probeSockets(ctx, addresses, socketauthority.Config{})
	wg.Wait()
	if p.directoryFailed {
		results = append(results, Check{Kind: Directory, Status: Failed, Reason: "directory_unavailable"})
	}
	if len(relays) == 0 {
		return append(results, Check{Kind: Relay, Status: Skipped, Reason: "no_relay"})
	}
	return append(results, relays...)
}

func (p probePlan) probeSockets(ctx context.Context, addresses []Address, config socketauthority.Config) []Check {
	if len(addresses) == 0 || ctx.Err() != nil {
		return skippedSockets("no_candidate")
	}
	ips := make([]netip.Addr, len(addresses))
	for i, addr := range addresses {
		ips[i] = addr.IP
	}
	// A private authority cannot consume real transfer reservations or retain a
	// lease across runs. Its only path mirrors the complete first ICE allocation.
	authority := socketauthority.New(config)
	defer authority.Close()
	const localID = 1
	lease, err := authority.Acquire([16]byte{localID}, localID, [16]byte{localID}, ips)
	if err != nil {
		checks := skippedSockets("udp_unavailable")
		checks[0] = result(UDP, err)
		return checks
	}
	defer lease.Close()
	checks := []Check{result(UDP, nil), result(TCP, lease.PrepareTCP())}
	mux, release, err := lease.Claim()
	if err != nil {
		return append(checks, result(STUN, err))
	}
	defer release()
	return append(checks, probeSTUN(ctx, mux, lease.Endpoints(), p.pool)...)
}

func skippedSockets(reason string) []Check {
	return []Check{{Kind: UDP, Status: Skipped, Reason: reason}, {Kind: TCP, Status: Skipped, Reason: reason}, {Kind: STUN, Status: Skipped, Reason: reason}}
}

func probeSTUN(ctx context.Context, mux hoststun.Binding, endpoints []netip.AddrPort, pool icepolicy.ICEEndpointPool) []Check {
	// Sample the first selected socket of each family, not every address on
	// multihomed hosts. Each result identifies exactly which source was tested.
	var wg sync.WaitGroup
	var groups [2][]Check
	for i := range groups {
		for _, local := range endpoints {
			if local.Addr().Is4() != (i == 0) {
				continue
			}
			wg.Go(func() { groups[i] = probeFamily(ctx, mux, local, pool) })
			break
		}
	}
	wg.Wait()
	return append(groups[0], groups[1]...)
}

func probeFamily(ctx context.Context, mux hoststun.Binding, local netip.AddrPort, pool icepolicy.ICEEndpointPool) []Check {
	now := time.Now()
	profile := icepolicy.SelectAttemptProfile(pool, icepolicy.SelectionRequest{
		NetworkGenerationID: "1", WaveID: strconv.FormatInt(now.UnixNano(), 10), Sequence: 1, Now: now,
		IPv4: local.Addr().Is4(), IPv6: local.Addr().Is6(),
	}, icepolicy.GenerationFacts{})
	connection, err := iceconfig.NewDirect(profile.URLs())
	servers := connection.DiscoveryServers()
	if err != nil || len(servers) == 0 {
		return []Check{{Kind: STUN, Local: local.Addr().String(), Status: Skipped, Reason: "no_stun"}}
	}
	checks := make([]Check, len(servers))
	var wg sync.WaitGroup
	for i, server := range servers {
		wg.Go(func() {
			started := time.Now()
			_, err := hoststun.Discover(ctx, mux, local, server, false)
			check := result(STUN, err)
			check.DurationMS = time.Since(started).Milliseconds()
			check.Local = local.Addr().String()
			check.Target = net.JoinHostPort(server.Host, strconv.Itoa(int(server.Port)))
			checks[i] = check
		})
	}
	wg.Wait()
	return checks
}

func probeRelay(ctx context.Context, address string) Check {
	started := time.Now()
	ctx, cancel := context.WithTimeout(ctx, hoststun.Timeout)
	defer cancel()
	var mu sync.Mutex
	var stage string
	err := relayv2.ProbeWebSocket(ctx, address, func(event relayv2.DialStage) {
		if event.Failure != nil {
			mu.Lock()
			stage = event.Stage
			mu.Unlock()
		}
	})
	check := result(Relay, err)
	check.DurationMS = time.Since(started).Milliseconds()
	// An endpoint can contain a signed path or query. Never echo either, or
	// errors from the dialer that may contain the complete URL.
	if u, err := url.Parse(address); err == nil {
		check.Target = u.Host
	}
	if check.Reason == "unreachable" {
		mu.Lock()
		defer mu.Unlock()
		if dial, ok := errors.AsType[*relayv2.WebSocketDialError](err); ok && dial.StatusCode != 0 {
			check.Reason = "websocket_rejected"
		} else if stage != "" {
			check.Reason = stage + "_failed"
		} else {
			check.Reason = "websocket_failed"
		}
	}
	return check
}

func result(kind string, err error) Check {
	if err != nil {
		return Check{Kind: kind, Status: Failed, Reason: failure(err)}
	}
	return Check{Kind: kind, Status: Passed}
}

func failure(err error) string {
	if errors.Is(err, context.Canceled) {
		return "canceled"
	}
	if timeout, ok := errors.AsType[net.Error](err); ok && timeout.Timeout() {
		return "timeout"
	}
	if _, ok := errors.AsType[*net.DNSError](err); ok {
		return "dns_failed"
	}
	if errors.Is(err, os.ErrPermission) {
		return "permission_denied"
	}
	return "unreachable"
}
