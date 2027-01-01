package networkdoctor

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/windshare/windshare/connectivity/hoststun"
	"github.com/windshare/windshare/connectivity/iceconfig"
	"github.com/windshare/windshare/connectivity/icepolicy"
	"github.com/windshare/windshare/connectivity/proxyroute"
	"github.com/windshare/windshare/connectivity/socketauthority"
	"github.com/windshare/windshare/transport/relayv2"
)

func (p probePlan) run(ctx context.Context, plan socketPlan, snapshotErr error) []Check {
	ctx, cancel := context.WithTimeout(ctx, hoststun.Timeout+time.Second)
	defer cancel()
	// Keep output stable regardless of which service replies first.
	relays := make([]Check, len(p.relays))
	var wg sync.WaitGroup
	for i, candidate := range p.relays {
		wg.Go(func() { relays[i] = probeRelay(ctx, candidate, proxyroute.DefaultTransport()) })
	}
	var results []Check
	if snapshotErr != nil {
		results = skippedSockets(SnapshotUnavailable)
	} else {
		results = p.probeSockets(ctx, plan, socketauthority.Config{})
	}
	wg.Wait()
	results = append(results, p.checks...)
	return append(results, relays...)
}

func (p probePlan) probeSockets(ctx context.Context, plan socketPlan, config socketauthority.Config) []Check {
	if err := ctx.Err(); err != nil {
		return skippedSockets(failure(err))
	}
	if len(plan.bind.Primary) == 0 && !plan.bind.HostOnly.IsValid() {
		return skippedSockets(NoCandidate)
	}
	// A private authority cannot consume real transfer reservations or retain a
	// lease across runs. Its only path mirrors the complete first ICE allocation.
	authority := socketauthority.New(config)
	defer authority.Close()
	const localID = 1
	lease, err := authority.AcquirePlan([16]byte{localID}, localID, [16]byte{localID}, plan.bind)
	if err != nil {
		checks := skippedSockets(UDPUnavailable)
		checks[0] = result(UDP, err)
		return checks
	}
	defer lease.Close()
	tcpErr := lease.PrepareTCP()
	udpFailures, tcpFailures := lease.BindFailures()
	checks := bindChecks(UDP, nil, udpFailures, lease.Endpoints())
	checks = append(checks, bindChecks(TCP, tcpErr, tcpFailures, lease.TCPEndpoints())...)
	if p.stunBlocked != "" {
		return append(checks, skipped(STUN, p.stunBlocked))
	}
	mux, release, err := lease.Claim()
	if err != nil {
		return append(checks, result(STUN, err))
	}
	defer release()
	endpoints, _ := lease.PrimaryEndpoints()
	if len(endpoints) == 0 {
		return append(checks, skipped(STUN, NoCandidate))
	}
	return append(checks, probeSTUN(ctx, mux, plan.stunSamples(endpoints), p.pool)...)
}

// One aggregate success is sufficient on the normal path. A partial bind
// needs both sides of the evidence, especially when only a LAN socket survived.
func bindChecks(kind Kind, err error, failures []socketauthority.BindFailure, endpoints []netip.AddrPort) []Check {
	if len(failures) == 0 {
		return []Check{result(kind, err)}
	}
	var checks []Check
	for _, failure := range failures {
		check := result(kind, failure.Err)
		check.Local = failure.Address.String()
		checks = append(checks, check)
	}
	for _, endpoint := range endpoints {
		checks = append(checks, Check{Kind: kind, Status: Passed, Local: endpoint.Addr().String()})
	}
	return checks
}

func skippedSockets(reason Reason) []Check {
	return []Check{skipped(UDP, reason), skipped(TCP, reason), skipped(STUN, reason)}
}

// The preferred interface can have different policy routes for TCP and UDP.
// Stay on that interface even if a VPN offers a more attractive UDP route.
func (p socketPlan) stunSamples(endpoints []netip.AddrPort) [2]netip.AddrPort {
	var locals [2]netip.AddrPort
	for i, endpoint := range endpoints {
		// Route evidence and ICE use native IPv4 even when the socket reports a mapped address.
		local := netip.AddrPortFrom(endpoint.Addr().Unmap(), endpoint.Port())
		slot := 0
		if local.Addr().Is6() {
			slot = 1
		}
		if !locals[slot].IsValid() {
			locals[slot] = local
			continue
		}
		current, next := p.primary[locals[slot].Addr()], p.primary[local.Addr()]
		if current.route == tcpOnlyDefault && current.index == next.index && next.route == udpEligibleDefault {
			slog.Debug("network_doctor_stun_source_changed", "operation", "doctor_network", "family", hoststun.Family(local.Addr()), "reason", "tcp_policy_only", "primary_position", i+1)
			locals[slot] = local
		}
	}
	return locals
}

func probeSTUN(ctx context.Context, mux hoststun.Binding, locals [2]netip.AddrPort, pool icepolicy.ICEEndpointPool) []Check {
	// Both families share one STUN server budget.
	var ips []netip.Addr
	for _, local := range locals {
		if local.IsValid() {
			ips = append(ips, local.Addr())
		}
	}
	now := time.Now()
	request := icepolicy.NewSelectionRequest(1, now, 1, now, ips)
	profile := icepolicy.SelectAttemptProfile(pool, request, icepolicy.GenerationFacts{})
	connection, err := iceconfig.NewDirect(profile.URLs())
	if err != nil {
		return []Check{inspectionError(STUN, NetworkInvalid)}
	}
	servers := connection.DiscoveryServers()
	selected := profile.Endpoints()
	// Allocate the backing array before starting workers so writes to individual
	// results cannot race a slice growth or reorder the report.
	checks := make([]Check, len(locals)*max(1, len(servers)))
	count := 0
	var wg sync.WaitGroup
	for _, local := range locals {
		if !local.IsValid() {
			continue
		}
		start := count
		for i, server := range servers {
			endpoint := selected[i]
			if !endpoint.SupportsFamilies(local.Addr().Is4(), local.Addr().Is6()) {
				continue
			}
			slot := count
			count++
			wg.Go(func() { checks[slot] = probeSTUNServer(ctx, mux, local, server, endpoint.Origin) })
		}
		if count == start {
			checks[count] = skipped(STUN, NoSTUN)
			checks[count].Local = local.Addr().String()
			count++
		}
	}
	wg.Wait()
	return checks[:count]
}

func probeSTUNServer(ctx context.Context, mux hoststun.Binding, local netip.AddrPort, server iceconfig.STUNServer, origin icepolicy.Origin) Check {
	started := time.Now()
	_, err := hoststun.Discover(ctx, mux, local, server, false)
	check := result(STUN, err)
	if errors.Is(err, hoststun.ErrNoUsableAddress) {
		check = skipped(STUN, NoSTUN)
	}
	check.DurationMS = time.Since(started).Milliseconds()
	check.Local = local.Addr().String()
	check.Target = net.JoinHostPort(server.Host, strconv.Itoa(int(server.Port)))
	switch origin {
	case icepolicy.OriginDirectory:
		check.Source = DirectorySTUN
	case icepolicy.OriginBuiltin:
		check.Source = BuiltinSTUN
	}
	return check
}

func probeRelay(ctx context.Context, target relayTarget, transport http.RoundTripper) Check {
	started := time.Now()
	ctx, cancel := context.WithTimeout(ctx, hoststun.Timeout)
	defer cancel()
	var mu sync.Mutex
	var stage string
	err := relayv2.ProbeWebSocket(ctx, target.address, transport, func(event relayv2.DialStage) {
		if event.Failure != nil {
			mu.Lock()
			stage = event.Stage
			mu.Unlock()
		}
	})
	mu.Lock()
	failedStage := stage
	mu.Unlock()
	check := relayResult(err, failedStage)
	check.Source, check.ProfileNumber = target.source, target.profileNumber
	check.DurationMS = time.Since(started).Milliseconds()
	// An endpoint can contain a signed path or query. Never echo either, or
	// errors from the dialer that may contain the complete URL.
	if u, err := url.Parse(target.address); err == nil {
		check.Target = u.Host
	}
	return check
}

func relayResult(err error, stage string) Check {
	check := result(Relay, err)
	if check.Reason != Unreachable {
		return check
	}
	// Both hops can fail TLS or return 407. Only the transport knows whether
	// the failure occurred before the tunnel reached the relay.
	if proxy := proxyroute.OnlyFailure(err); proxy != nil {
		check.Reason = Reason(proxy.Problem)
		check.ProxyStatus = proxy.Status
		return check
	}
	if dial, ok := errors.AsType[*relayv2.WebSocketDialError](err); ok && dial.StatusCode != 0 {
		check.HTTPStatus = dial.StatusCode
		check.Reason = WebSocketRejected
		if _, ok := errors.AsType[*relayv2.WebSocketRouteError](err); ok {
			check.Reason = WebSocketRouteMissing
		}
		return check
	}
	switch stage {
	case "tcp":
		check.Reason = TCPFailed
	case "tls":
		check.Reason = TLSFailed
	default:
		check.Reason = WebSocketFailed
	}
	return check
}

func result(kind Kind, err error) Check {
	if err != nil {
		return Check{Kind: kind, Status: Failed, Reason: failure(err)}
	}
	return Check{Kind: kind, Status: Passed}
}

func failure(err error) Reason {
	if errors.Is(err, context.Canceled) {
		return Canceled
	}
	if timeout, ok := errors.AsType[net.Error](err); ok && timeout.Timeout() {
		return TimedOut
	}
	if _, ok := errors.AsType[*net.DNSError](err); ok {
		// The probe target still names the relay when the lookup failed
		// before reaching the proxy. Only the transport can identify that hop.
		if proxy := proxyroute.OnlyFailure(err); proxy != nil && proxy.Problem == proxyroute.Connection {
			return ProxyDNSFailed
		}
		return DNSFailed
	}
	if errors.Is(err, os.ErrPermission) {
		return PermissionDenied
	}
	return Unreachable
}
