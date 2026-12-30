// Package community owns the native pull-only peer cache. Signed gossip and live
// reachability have independent lifetimes and are never imported into directory trust.
package community

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/windshare/windshare/connectivity/publicdial"
	"github.com/windshare/windshare/connectivity/relayplan"
	"github.com/windshare/windshare/connectivity/relayretry"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/serviceauthority"
	"github.com/windshare/windshare/engine/internal/statefile"
)

const (
	maximumPeers          = 64
	sampleSize            = 8
	fanout                = 2
	maxTierAttempts       = 4
	maxSeedAttempts       = 8
	defaultSeedPullBudget = 6 * time.Second
	minWarmValidity       = 2 * time.Minute
	requestTimeout        = 4 * time.Second
	exchangePath          = "/discovery/v1/peers"
)

type Scope struct {
	Origin     string
	Generation uint64
}

// A live descriptor binds the identity even when a delegated route supplies
// no public address. Only direct observations can contribute STUN endpoints.
type hostObservation struct {
	generation    uint64
	until         time.Time
	publicIP      netip.Addr
	stun          []string
	delegatedSite string
}

type peer struct {
	raw                     json.RawMessage
	d                       serviceauthority.GossipDescriptor
	host                    hostObservation
	origins                 map[string]time.Time // Origin proof expiries within host.generation
	relaySuppressedUntil    time.Time
	relaySuppressedIssuedAt uint64
	failures                map[Scope]probeBackoff
}

type Client interface {
	RelayOrigin(string) (*url.URL, error)
	Permits(netip.Addr) bool
	HTTPClient() *http.Client
	DoObserved(*http.Request) (*http.Response, publicdial.Peer, error)
}

type Pool struct {
	deadlines      *relayretry.Deadlines
	client         Client
	http           *http.Client
	path           string
	now            func() time.Time
	sink           diagnostics.Sink
	seedPullBudget time.Duration
	ctx            context.Context
	cancel         context.CancelFunc
	workers        sync.WaitGroup
	mu             sync.Mutex
	closed         bool
	peers          map[string]peer
	registrations  registrationBudget
	cycle          *refreshCycle
	relayVerified  chan struct{}
	cursor         int
	// Isolate background warming from foreground on-demand Verify() slots so
	// stalled background probes cannot head-of-line block share fallback, while
	// keeping warmProbes sized to fanout so coalesced foreground callers never
	// queue behind background probes.
	warmProbes       chan struct{}
	verifyProbes     chan struct{}
	inflight         map[probeKey]*verification
	seedChecks       map[string]*seedSample
	discoveryChanged chan struct{}
}

func New(path string, client Client, now func() time.Time, sink diagnostics.Sink) *Pool {
	return NewWithDeadlines(path, client, now, sink, &relayretry.Deadlines{})
}

func NewWithDeadlines(path string, client Client, now func() time.Time, sink diagnostics.Sink, deadlines *relayretry.Deadlines) *Pool {
	ctx, cancel := context.WithCancel(context.Background())
	p := &Pool{
		deadlines:      deadlines,
		client:         client,
		http:           client.HTTPClient(),
		now:            now,
		sink:           sink,
		seedPullBudget: defaultSeedPullBudget,
		ctx:            ctx,
		cancel:         cancel,
		peers:          make(map[string]peer),
		warmProbes:     make(chan struct{}, fanout),
		verifyProbes:   make(chan struct{}, fanout),
		inflight:       make(map[probeKey]*verification),
		seedChecks:     make(map[string]*seedSample),
	}
	if path != "" {
		p.path = filepath.Join(statefile.StateDirectory(path), "community-peers.json")
		if f, err := os.Open(p.path); err == nil {
			data, err := readBounded(f, maximumPeers*(serviceauthority.MaximumDescriptorBytes+1)+2)
			_ = f.Close()
			var entries []json.RawMessage
			if err == nil && json.Unmarshal(data, &entries) == nil && len(entries) <= maximumPeers {
				for _, r := range entries {
					p.accept(r, "cache")
				}
			}
		}
	}
	return p
}

// Close aborts pool-owned refreshes and probes and joins their goroutines
// before releasing idle HTTP connections.
func (p *Pool) Close() {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.closed = true
	p.cancel()
	p.mu.Unlock()
	p.workers.Wait()
	p.http.CloseIdleConnections()
}
func (p *Pool) trace(event, source, reason string) {
	if p.sink.Enabled() {
		p.sink.Emit(diagnostics.New(event, diagnostics.Fields{"source": diagnostics.Text(source), "reason": diagnostics.Text(reason)}).At(p.now()))
	}
}
func readBounded(r io.Reader, n int) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, int64(n+1)))
	if len(b) > n {
		return nil, serviceauthority.ErrFormat
	}
	return b, err
}
func (p *Pool) accept(raw json.RawMessage, source string) bool {
	return p.acceptIdentity(raw, source) != ""
}

func (p *Pool) acceptIdentity(raw json.RawMessage, source string) string {
	d, err := serviceauthority.InspectGossip(raw, p.now())
	if err == nil {
		_, err = p.client.RelayOrigin(d.RelayBaseURL())
	}
	if err != nil {
		p.trace("community_descriptor_rejected", source, err.Error())
		return ""
	}
	if !d.OffersCommunityService() {
		p.rejectNonCommunity(d, source)
		return ""
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	key := d.RelayEndpoint
	old, ok := p.peers[key]
	if ok && old.d.NodeKey != d.NodeKey && old.host.until.After(p.now()) {
		p.trace("community_descriptor_rejected", source, "endpoint_bound_to_live_key")
		return ""
	}
	if ok && old.d.ExpiresAt >= d.ExpiresAt {
		if old.d.NodeKey == d.NodeKey {
			return key
		}
		return ""
	}
	if !ok && len(p.peers) >= maximumPeers {
		oldest := evictionCandidate(p.peers, p.now())
		if oldest == "" {
			return ""
		}
		delete(p.peers, oldest)
		p.trace("community_descriptor_evicted", oldest, "capacity")
	}
	if old.d.NodeKey != d.NodeKey || old.d.PublicRelay != d.PublicRelay || old.d.Services != d.Services {
		old.host = hostObservation{}
		old.origins = nil
		old.relaySuppressedUntil = time.Time{}
		old.relaySuppressedIssuedAt = 0
		old.failures = nil
	}
	// Preserve live relay suppression and scoped probe backoff across same-key
	// gossip refreshes so broken or Sybil peers cannot reset cooldowns by re-signing.
	p.peers[key] = peer{
		raw:                     bytes.Clone(raw),
		d:                       d,
		host:                    old.host,
		origins:                 old.origins,
		relaySuppressedUntil:    old.relaySuppressedUntil,
		relaySuppressedIssuedAt: old.relaySuppressedIssuedAt,
		failures:                old.failures,
	}
	p.trace("community_descriptor_accepted", source, key)
	return key
}

func (p *Pool) rejectNonCommunity(d serviceauthority.GossipDescriptor, source string) {
	reason := "no_community_service"
	switch {
	case d.Authority != nil:
		reason = "authority_managed"
	case d.PublicRelay == serviceauthority.RelayDisabled:
		reason = "contribution_disabled"
	}
	if d.Authority != nil || d.PublicRelay == serviceauthority.RelayDisabled {
		p.mu.Lock()
		if old, ok := p.peers[d.RelayEndpoint]; ok && old.d.NodeKey == d.NodeKey && d.IssuedAt >= old.d.IssuedAt {
			delete(p.peers, d.RelayEndpoint)
		}
		p.mu.Unlock()
	}
	p.trace("community_descriptor_rejected", source, reason)
}

func (p *Pool) records() []peer {
	now := p.now()
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]peer, 0, len(p.peers))
	for k, v := range p.peers {
		if int64(v.d.ExpiresAt) <= now.Unix() {
			delete(p.peers, k)
			continue
		}
		v.origins = maps.Clone(v.origins)
		v.failures = maps.Clone(v.failures)
		out = append(out, v)
	}
	slices.SortFunc(out, func(a, b peer) int { return strings.Compare(a.d.RelayEndpoint, b.d.RelayEndpoint) })
	return out
}

func (p *Pool) Candidates(scope Scope) []relayplan.Candidate {
	if p == nil {
		return nil
	}
	now := p.now()
	var result []relayplan.Candidate
	for _, entry := range p.records() {
		d := entry.d
		if d.Authority != nil || d.PublicRelay != serviceauthority.RelayAnonymous || !d.Services.Relay {
			continue
		}
		if entry.relaySuppressed(now) {
			continue
		}
		var cooldownUntil time.Time
		failure, recentFailure := entry.failureState(scope, now)
		if recentFailure && failure.blocksVerification(now) {
			continue
		}
		if recentFailure && failure.until.After(now) {
			cooldownUntil = failure.until
		}
		u, _ := url.Parse(d.RelayEndpoint)
		_, err := netip.ParseAddr(u.Hostname())
		result = append(result, relayplan.Candidate{
			Source:        relayplan.Community,
			URL:           d.RelayBaseURL(),
			Identity:      d.RelayEndpoint,
			Verified:      entry.verified(scope, now),
			FailureDomain: entry.failureDomain(scope, now),
			IPLiteral:     err == nil,
			CooldownUntil: cooldownUntil,
			ProbeFailed:   recentFailure,
		})
	}
	return result
}

func (p *Pool) sample(ctx context.Context, target string) ([]string, error) {
	origin, err := p.client.RelayOrigin(target)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, origin.JoinPath(exchangePath).String(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := p.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, errors.New(resp.Status)
	}
	data, err := readBounded(resp.Body, sampleSize*(serviceauthority.MaximumDescriptorBytes+1)+2)
	if err != nil {
		return nil, err
	}
	var entries []json.RawMessage
	if json.Unmarshal(data, &entries) != nil || len(entries) > sampleSize {
		return nil, serviceauthority.ErrFormat
	}
	var accepted []string
	for _, entry := range entries {
		if id := p.acceptIdentity(entry, target); id != "" {
			accepted = append(accepted, id)
		}
	}
	if len(accepted) == 0 {
		return nil, errors.New("empty or outdated discovery sample")
	}
	return accepted, nil
}
