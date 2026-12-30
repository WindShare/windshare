package community

import (
	"context"
	"crypto/rand"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/windshare/windshare/connectivity/proxyroute"
	"github.com/windshare/windshare/connectivity/publicdial"
	"github.com/windshare/windshare/connectivity/relayretry"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/networkendpoint"
	"github.com/windshare/windshare/core/serviceauthority"
	v2 "github.com/windshare/windshare/relay/protocol/v2"
	"github.com/windshare/windshare/transport/relayv2"
)

func (p *Pool) verify(ctx context.Context, scope Scope, d serviceauthority.GossipDescriptor) (hostObservation, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	base, err := p.client.RelayOrigin(d.RelayBaseURL())
	if err != nil {
		return hostObservation{}, &probeError{kind: probeFailureRejected, reason: "invalid_origin", cause: err}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base.JoinPath("/.well-known/windshare").String(), nil)
	if err != nil {
		return hostObservation{}, &probeError{kind: probeFailureRejected, reason: "invalid_request", cause: err}
	}
	resp, remote, err := p.client.DoObserved(req)
	if err != nil {
		return hostObservation{}, &probeError{kind: probeFailureTransient, reason: "descriptor_fetch_failed", cause: err}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= http.StatusInternalServerError {
			return hostObservation{}, &probeError{kind: probeFailureTransient, reason: "descriptor_http_transient", cause: errors.New(resp.Status)}
		}
		return hostObservation{}, &probeError{kind: probeFailureRejected, reason: "descriptor_http_rejected", cause: errors.New(resp.Status)}
	}
	raw, err := readBounded(resp.Body, serviceauthority.MaximumDescriptorBytes)
	if err != nil {
		if errors.Is(err, serviceauthority.ErrFormat) {
			return hostObservation{}, &probeError{kind: probeFailureRejected, reason: "descriptor_oversized", cause: err}
		}
		return hostObservation{}, &probeError{kind: probeFailureTransient, reason: "descriptor_read_failed", cause: err}
	}
	key, err := serviceauthority.PublicKey(d.NodeKey)
	if err != nil {
		return hostObservation{}, &probeError{kind: probeFailureRejected, reason: "descriptor_key_invalid", cause: err}
	}
	live, err := serviceauthority.VerifyDescriptor(raw, key, p.now())
	if err != nil {
		return hostObservation{}, &probeError{kind: probeFailureRejected, reason: "descriptor_invalid", cause: err}
	}
	if live.RelayEndpoint != d.RelayEndpoint || remote.Route == "" {
		return hostObservation{}, &probeError{kind: probeFailureRejected, reason: "descriptor_endpoint_or_policy", cause: serviceauthority.ErrFormat}
	}
	if live.Authority != nil || live.PublicRelay == serviceauthority.RelayDisabled {
		reason := "live_disabled"
		if live.Authority != nil {
			reason = "live_authority"
		}
		return hostObservation{}, &probeError{kind: probeFailureEvict, reason: reason, issuedAt: live.IssuedAt, cause: serviceauthority.ErrFormat}
	}
	until := time.Unix(int64(live.ExpiresAt), 0)
	host := hostObservation{
		generation: scope.Generation,
		until:      until,
	}
	if remote.Route == publicdial.DirectPublic {
		host.publicIP = remote.PublicIP
		host.stun = p.stunAddresses(live, remote.PublicIP, base.Hostname())
	} else {
		host.delegatedSite = quotaSite(base.Hostname())
		if p.sink.Enabled() {
			p.sink.Emit(diagnostics.New("community_delegated_route", diagnostics.Fields{
				"endpoint":           diagnostics.Text(d.RelayEndpoint),
				"network_generation": diagnostics.Uint(scope.Generation),
				"route":              diagnostics.Text(string(remote.Route)),
				"stun_offered":       diagnostics.Bool(live.Services.STUN),
			}).At(p.now()))
		}
	}
	if d.Services.Relay && d.PublicRelay == serviceauthority.RelayAnonymous {
		if !live.Services.Relay || live.PublicRelay != serviceauthority.RelayAnonymous {
			// Admit origin-independent STUN from the freshly signed live descriptor
			// even while anonymous relaying is temporarily exhausted or unavailable.
			p.rememberHost(d, host)
			return hostObservation{}, &probeError{
				kind:         probeFailureRelayUnavailable,
				reason:       liveRelayReason(live),
				until:        until,
				issuedAt:     live.IssuedAt,
				hostVerified: true,
				cause:        errors.New("anonymous relay unavailable"),
			}
		}
		if err := p.verifyRelayOrigin(ctx, live, scope.Origin); err != nil {
			p.rememberHost(d, host)
			pe := classifyProbeError(err)
			pe.hostVerified = true
			return hostObservation{}, pe
		}
		return host, nil
	}
	if !host.publicIP.IsValid() {
		return hostObservation{}, &probeError{kind: probeFailureRejected, reason: "stun_requires_public_peer", cause: publicdial.ErrAddress}
	}
	return host, nil
}

func (p *Pool) verifyRelayOrigin(ctx context.Context, live serviceauthority.Descriptor, origin string) error {
	// Registration on another share can race the descriptor fetch. Only
	// the upgrade is throttled, so independent STUN evidence remains valid.
	if until := p.deadlines.Until(live.RelayEndpoint, p.now()); !until.IsZero() {
		return &relayretry.Deferred{Until: until}
	}
	var id v2.ShareID
	rand.Read(id[:])
	ep, err := v2.RelayEndpointForShare(live.RelayBaseURL(), id)
	if err != nil {
		return &probeError{kind: probeFailureRejected, reason: "invalid_relay_endpoint", cause: err}
	}
	ws, resp, err := websocket.Dial(ctx, ep.DialURL, &websocket.DialOptions{HTTPClient: p.http, HTTPHeader: http.Header{"Origin": {origin}}}) //nolint:bodyclose
	if err != nil {
		if resp != nil {
			now := p.now()
			if delay := relayv2.UpgradeRetryAfter(resp, now); delay > 0 && proxyroute.OnlyFailure(err) == nil {
				p.deadlines.Extend(live.RelayEndpoint, now, now.Add(delay))
				return &relayretry.Deferred{Until: p.deadlines.Until(live.RelayEndpoint, now)}
			}
			switch {
			case resp.StatusCode == http.StatusForbidden:
				return &probeError{kind: probeFailureRejected, reason: "origin_forbidden", cause: err}
			case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= http.StatusInternalServerError:
				return &probeError{kind: probeFailureTransient, reason: "relay_upgrade_transient", cause: err}
			case resp.StatusCode >= http.StatusBadRequest && resp.StatusCode < http.StatusInternalServerError:
				return &probeError{kind: probeFailureRejected, reason: "relay_upgrade_rejected", cause: err}
			}
		}
		return &probeError{kind: probeFailureTransient, reason: "relay_upgrade_failed", cause: err}
	}
	_ = ws.CloseNow()
	return nil
}

func (p *Pool) stunAddresses(live serviceauthority.Descriptor, ip netip.Addr, relayHost string) []string {
	var stun []string
	if live.Services.STUN {
		for _, address := range live.STUN {
			normalized, err := networkendpoint.NormalizeSTUN(address)
			if err != nil {
				continue
			}
			host, port, err := net.SplitHostPort(strings.TrimPrefix(normalized, "stun:"))
			if err != nil || !strings.EqualFold(host, relayHost) {
				p.trace("community_stun_rejected", address, "host_mismatch")
				continue
			}
			// Pion receives a checked numeric destination. No later DNS lookup
			// can change the address between ICE selection and the UDP write.
			stun = append(stun, "stun:"+net.JoinHostPort(ip.String(), port))
			p.trace("community_stun_verified", address, ip.String())
		}
	}
	return stun
}

func (h hostObservation) valid(generation uint64, at time.Time) bool {
	return h.generation == generation && h.until.After(at)
}

func (p peer) verified(scope Scope, now time.Time) bool {
	return p.host.valid(scope.Generation, now) && p.origins[scope.Origin].After(now)
}

func (p peer) hasVerifiedOrigin(now time.Time) bool {
	for _, until := range p.origins {
		if until.After(now) {
			return true
		}
	}
	return false
}

// Multiple frontends can use the same live node. Keep proof lifetimes
// independent: a successful handshake on one must never renew another.
func (p *peer) verifyOrigin(origin string, until, now time.Time) {
	if p.origins == nil {
		p.origins = make(map[string]time.Time)
	}
	var oldest string
	for name, expiry := range p.origins {
		if !expiry.After(now) {
			delete(p.origins, name)
		} else if oldest == "" || expiry.Before(p.origins[oldest]) {
			oldest = name
		}
	}
	if _, known := p.origins[origin]; !known && len(p.origins) >= maxScopesPerPeer {
		delete(p.origins, oldest)
	}
	p.origins[origin] = until
}

func (p *Pool) rememberHost(d serviceauthority.GossipDescriptor, host hostObservation) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if latest, ok := p.observeHostLocked(d, host); ok {
		p.peers[d.RelayEndpoint] = latest
	}
}

func (p *Pool) observeHostLocked(d serviceauthority.GossipDescriptor, host hostObservation) (peer, bool) {
	latest, ok := p.peers[d.RelayEndpoint]
	if !ok || latest.d.NodeKey != d.NodeKey || latest.d.PublicRelay != d.PublicRelay ||
		latest.d.Services != d.Services || latest.host.generation > host.generation {
		return peer{}, false
	}
	if latest.host.generation != host.generation {
		latest.origins = nil
	}
	latest.host = host
	return latest, true
}

func (p *Pool) rememberLocked(d serviceauthority.GossipDescriptor, scope Scope, host hostObservation) bool {
	latest, ok := p.observeHostLocked(d, host)
	if !ok {
		return false
	}
	if d.Services.Relay && d.PublicRelay == serviceauthority.RelayAnonymous {
		latest.verifyOrigin(scope.Origin, host.until, p.now())
		if p.relayVerified != nil {
			close(p.relayVerified)
			p.relayVerified = nil
		}
	}
	latest.clearFailure(scope)
	p.peers[d.RelayEndpoint] = latest
	return true
}
