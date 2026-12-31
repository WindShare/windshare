package networkruntime

import (
	"fmt"
	"slices"
	"sync"

	"github.com/windshare/windshare/connectivity/relayplan"
	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/link"
	"github.com/windshare/windshare/core/networkendpoint"
	"github.com/windshare/windshare/core/nodedirectory"
	"github.com/windshare/windshare/engine/networkconfig"
	"github.com/windshare/windshare/engine/networkdirectory"
	"github.com/windshare/windshare/engine/relayprofile"
)

func (s Selection) networkLookup() func(string) (relayplan.Candidate, bool) {
	candidates := s.Plan.NetworkCandidates()
	known := make(map[string]relayplan.Candidate, len(candidates))
	for _, c := range candidates {
		known[c.URL] = c
	}
	return func(url string) (relayplan.Candidate, bool) {
		if relay := s.Discovery.Resolved(); relay != nil && relay.Candidate.URL == url {
			return relay.Candidate, true
		}
		c, ok := known[url]
		return c, ok
	}
}

// PublishRelayHints retains pending registrations so a healthy relay can publish
// immediately. An initial registration that has already ended cannot serve this share.
func (selection Selection) PublishRelayHints(capability *link.Link, selected []string) []networkconfig.Candidate {
	capability.Relays, capability.NodeAliases = nil, nil
	var published []networkconfig.Candidate
	network := selection.Plan.NetworkCandidates()
	if relay := selection.Discovery.Resolved(); relay != nil {
		network = append(network, relay.Candidate)
	}
	for _, group := range [][]relayplan.Candidate{selection.Plan.Configured, network} {
		for _, candidate := range group {
			if !slices.Contains(selected, candidate.URL) {
				continue
			}
			if candidate.Source == relayplan.Community && !candidate.Verified && !selection.communityVerified(candidate.URL) {
				continue
			}
			published = append(published, decisionCandidate(candidate))
			if candidate.Alias != "" && selection.useAliases {
				capability.NodeAliases = append(capability.NodeAliases, candidate.Alias)
			} else {
				capability.Relays = append(capability.Relays, candidate.URL)
			}
		}
	}
	return published
}

func (selection Selection) communityVerified(address string) bool {
	ready := func(reg relayprofile.Registration) bool {
		return reg.PublicURL == address && reg.Community != nil && reg.Community.Ready.Load()
	}
	return slices.ContainsFunc(selection.Relays, ready) || slices.ContainsFunc(selection.Standby, ready)
}

func decisionCandidate(candidate relayplan.Candidate) networkconfig.Candidate {
	return networkconfig.Candidate{URL: candidate.URL, Alias: candidate.Alias, Source: string(candidate.Source), Configured: candidate.Source == relayplan.Configured,
		CooldownUntil: candidate.CooldownUntil, ServerRetryAt: candidate.ServerRetryAt}
}

// Resolve returns immediately usable endpoints and optional bounded expansion.
// The relay race owns expansion so known paths never wait for an unknown alias.
func (r *Runtime) Resolve(capability link.Link) ([]string, relayset.CandidateDiscovery, error) {
	if len(capability.Relays)+len(capability.NodeAliases) > link.MaximumRelayHints {
		return nil, nil, link.ErrMalformedLink
	}
	known := slices.Clone(capability.Relays)
	var unknown []string
	var snapshot nodedirectory.Snapshot
	usable := false
	if r.directory != nil {
		snapshot, usable = r.directory.Snapshot()
	}
	for _, alias := range capability.NodeAliases {
		if !nodedirectory.ValidAlias(alias) {
			return nil, nil, link.ErrMalformedLink
		}
		if endpoint, found := snapshot.Resolve(alias); usable && found {
			known = append(known, endpoint)
		} else {
			unknown = append(unknown, alias)
		}
	}
	known, err := uniqueEndpoints(known)
	if err != nil {
		// Directory entries already passed NormalizeRelay at verification.
		// A rejected endpoint here is a bad link hint, before any dial.
		return nil, nil, fmt.Errorf("%w: %w", link.ErrMalformedLink, err)
	}
	if len(unknown) == 0 {
		return known, nil, nil
	}
	if r.directory == nil {
		failure := unavailable(r.directoryError, networkdirectory.Unprovisioned)
		if len(known) > 0 {
			return known, func() ([]string, *relayset.PendingDiscovery) {
				return nil, &relayset.PendingDiscovery{Cause: failure}
			}, nil
		}
		return nil, nil, failure
	}
	discovery := &aliasDiscovery{directory: r.directory, diagnostics: r.diagnostics, shareID: capability.ShareID, unknown: unknown}
	return known, discovery.snapshot, nil
}

// VerifiedAliases is a reverse lookup for an already completed relay race.
// Cleanup must never start directory traffic or count a node that did not reply.
func (r *Runtime) VerifiedAliases(endpoints []string) []string {
	if r.directory == nil {
		return nil
	}
	snapshot, usable := r.directory.Snapshot()
	if !usable {
		return nil
	}
	seen := make(map[string]bool, len(endpoints))
	for _, raw := range endpoints {
		if endpoint, err := networkendpoint.NormalizeRelay(raw); err == nil {
			seen[endpoint.IdentityURL] = true
		}
	}
	var aliases []string
	for _, node := range snapshot.Payload().Nodes {
		if endpoint, err := networkendpoint.NormalizeRelay(node.Relay); err == nil && seen[endpoint.IdentityURL] {
			aliases = append(aliases, node.Alias)
		}
	}
	return aliases
}

// An alias can only be bound once under the directory's signed history. Keep
// those bindings across generations, never a failed or canceled lookup.
type aliasDiscovery struct {
	shareID     string
	mu          sync.Mutex
	directory   *networkdirectory.Directory
	diagnostics diagnostics.Sink
	unknown     []string
	resolved    []string
}

func (d *aliasDiscovery) snapshot() ([]string, *relayset.PendingDiscovery) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.unknown) == 0 {
		return slices.Clone(d.resolved), nil
	}
	lookup := d.directory.LookupAliases(d.unknown)
	missing := d.unknown[:0]
	for _, alias := range d.unknown {
		if address, found := lookup.Snapshot.Resolve(alias); found {
			d.resolved = append(d.resolved, address)
		} else {
			missing = append(missing, alias)
		}
	}
	if len(missing) < len(d.unknown) && d.diagnostics.Enabled() {
		cursor := lookup.Snapshot.Cursor()
		d.diagnostics.Emit(diagnostics.New("network_directory_alias_resolved", diagnostics.Fields{
			"share_id":       diagnostics.Text(d.shareID),
			"generation":     diagnostics.Uint(cursor.Generation),
			"serial":         diagnostics.Uint(cursor.Serial),
			"newly_resolved": diagnostics.Int(int64(len(d.unknown) - len(missing))),
			"remaining":      diagnostics.Int(int64(len(missing))),
		}))
	}
	d.unknown = missing
	resolved := slices.Clone(d.resolved)
	if len(missing) == 0 {
		return resolved, nil
	}
	pending := &relayset.PendingDiscovery{
		Refresh: lookup.Refresh, Changed: lookup.Changed,
		NetworkGeneration: lookup.NetworkGeneration,
		Cause:             ErrAliasUnresolved,
	}
	if lookup.Refresh != nil || lookup.RetryAfter > 0 {
		pending.Schedule = relayset.ScheduleDiscovery(lookup.RetryAfter)
	}
	if lookup.Failure != nil {
		pending.Cause = lookup.Failure
	}
	return resolved, pending
}

func uniqueEndpoints(endpoints []string) ([]string, error) {
	seen := map[string]bool{}
	var result []string
	for _, value := range endpoints {
		endpoint, err := networkendpoint.NormalizeRelay(value)
		if err != nil {
			return nil, err
		}
		if !seen[endpoint.IdentityURL] {
			seen[endpoint.IdentityURL] = true
			result = append(result, value)
		}
	}
	return result, nil
}
