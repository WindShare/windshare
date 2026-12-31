package networkruntime

import (
	"context"
	"slices"
	"time"

	"github.com/windshare/windshare/connectivity/relayplan"
	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/networkendpoint"
	"github.com/windshare/windshare/engine/internal/community"
	"github.com/windshare/windshare/engine/relayprofile"
)

func (s Selection) SenderStartup(admissions *relayset.NetworkAdmissions, sink diagnostics.Sink) *relayset.SenderStartup {
	startup := &relayset.SenderStartup{Admissions: admissions}
	if s.Discovery != nil && s.Discovery.Lookup != nil {
		startup.DiscoverCommunity = func(ctx context.Context) (relayplan.Candidate, bool) {
			c, ok := s.Discovery.Resolve(ctx)
			if ok {
				admissions.BindCommunity(c)
			}
			return c, ok
		}
	}
	if s.Discovery != nil && s.Discovery.Standbys != nil {
		startup.CommunityStandbys = func(ctx context.Context) []relayplan.Candidate {
			peers := s.Discovery.Standbys(ctx)
			for _, peer := range peers {
				admissions.BindCommunity(peer)
			}
			return peers
		}
	}
	if sink.Enabled() {
		startup.ObserveFallback = func(value relayset.Fallback) {
			if sink.Enabled() {
				sink.Emit(FallbackRecord(value))
			}
		}
	}
	return startup
}

// Keep the directory, configured identities and share sequence fixed. Only
// community proofs and current health may change before publication.
type shareDiscovery struct {
	runtime   *Runtime
	input     relayplan.Input
	discovery *community.Discovery
	scheduled []relayplan.Candidate
	slots     int
	startup   community.Startup
}

func (r *Runtime) startupDiscovery(input relayplan.Input, initial relayplan.Plan, discovery *community.Discovery) *community.Startup {
	slots := initial.CommunityStandbySlots()
	if discovery == nil || len(initial.DiscoverySeeds) == 0 && (!discovery.HasOverlap() || slots == 0) {
		return nil
	}
	input.CommunitySeeds = initial.DiscoverySeeds
	d := &shareDiscovery{
		runtime: r, input: input, discovery: discovery,
		scheduled: initial.NetworkCandidates(), slots: slots,
	}
	if len(input.CommunitySeeds) > 0 {
		d.startup.Lookup = d.discover
	}
	if slots > 0 {
		d.startup.Standbys = d.standbys
	}
	return &d.startup
}

func (d *shareDiscovery) eligible(peers []relayplan.Candidate) []relayplan.Candidate {
	r := d.runtime
	generation := d.discovery.Scope().Generation
	if generation != r.generation() {
		return nil
	}
	facts := d.input
	facts.Community = slices.DeleteFunc(peers, func(c relayplan.Candidate) bool {
		// A scheduled retry owns its identity even when its deadline expires.
		// Filter before ranking so it cannot occupy the only standby slot.
		return d.startup.Resolved(c.URL) != nil || slices.ContainsFunc(d.scheduled, func(peer relayplan.Candidate) bool {
			return peer.Identity == c.Identity
		})
	})
	if len(facts.Community) == 0 {
		return nil
	}
	facts.Now = r.now()
	facts.Observations = r.health.Snapshot(generation, facts.Now)
	plan, err := relayplan.Build(facts)
	if err != nil {
		return nil
	}
	return plan.UncooledCommunityCandidates()
}

func (d *shareDiscovery) discover(ctx context.Context) (relayplan.Candidate, relayprofile.Registration) {
	r := d.runtime
	started := time.Now()
	peers := d.discovery.Lookup(ctx, d.input.CommunitySeeds, d.eligible)
	var c relayplan.Candidate
	ok := len(peers) != 0
	if ok {
		c = peers[0]
	}
	if r.diagnostics.Enabled() {
		fields := networkendpoint.RelayDiagnosticFields(c.URL)
		fields["share_sequence"] = diagnostics.Uint(d.input.ShareSequence)
		fields["network_generation"] = diagnostics.Text(d.input.NetworkGeneration)
		fields["duration_ms"] = diagnostics.Millis(time.Since(started))
		fields["verified"] = diagnostics.Bool(ok)
		fields["canceled"] = diagnostics.Bool(ctx.Err() != nil)
		r.diagnostics.Emit(diagnostics.New("share_community_discovery", fields).At(r.now()))
	}
	if !ok {
		return relayplan.Candidate{}, relayprofile.Registration{}
	}
	return c, r.communityRegistration(c, d.discovery.Scope().Origin)
}

func (d *shareDiscovery) standbys(ctx context.Context) []relayplan.Candidate {
	r := d.runtime
	started := time.Now()
	candidates := d.discovery.Lookup(ctx, nil, d.eligible)
	peers := make([]community.Relay, min(d.slots, len(candidates)))
	for i := range peers {
		c := candidates[i]
		peers[i] = community.Relay{Candidate: c, Registration: r.communityRegistration(c, d.discovery.Scope().Origin)}
	}
	bound := d.startup.Bind(ctx, peers)
	if r.diagnostics.Enabled() {
		r.diagnostics.Emit(diagnostics.New("share_community_standbys", diagnostics.Fields{
			"share_sequence":     diagnostics.Uint(d.input.ShareSequence),
			"network_generation": diagnostics.Text(d.input.NetworkGeneration),
			"duration_ms":        diagnostics.Millis(time.Since(started)),
			"bound":              diagnostics.Int(int64(len(bound))),
		}).At(r.now()))
	}
	return bound
}
