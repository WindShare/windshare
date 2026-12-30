package networkruntime

import (
	"context"
	"iter"
	"slices"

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
		startup.CommunityStandbys = func(ctx context.Context) iter.Seq[[]relayplan.Candidate] {
			return func(yield func([]relayplan.Candidate) bool) {
				for peers := range s.Discovery.Standbys(ctx) {
					for _, peer := range peers {
						admissions.BindCommunity(peer)
					}
					if !yield(peers) {
						return
					}
				}
			}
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
	scope     community.Scope
	scheduled []relayplan.Candidate
	slots     int
	round     *community.RelayRound
	startup   community.Startup
}

func (r *Runtime) startupDiscovery(input relayplan.Input, scope community.Scope, initial relayplan.Plan, round *community.RelayRound) *community.Startup {
	if round == nil {
		return nil
	}
	input.CommunitySeeds = initial.DiscoverySeeds
	d := &shareDiscovery{
		runtime: r, input: input, scope: scope, round: round,
		scheduled: initial.NetworkCandidates(), slots: initial.CommunityStandbySlots(),
	}
	for _, c := range d.scheduled {
		round.Exclude(c.Identity)
	}
	if len(input.CommunitySeeds) > 0 {
		d.startup.Lookup = d.discover
	} else if d.slots == 0 || !round.Pending() {
		return nil
	}
	// A captured refresh can supply the first community peer even when
	// there is nothing for this share to look up in the foreground.
	if d.slots > 0 {
		d.startup.Standbys = d.standbys
	}
	return &d.startup
}

func (d *shareDiscovery) eligible(peers []relayplan.Candidate) []relayplan.Candidate {
	r := d.runtime
	if d.scope.Generation != r.generation() {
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
	facts.Observations = r.health.Snapshot(d.scope.Generation, facts.Now)
	plan, err := relayplan.Build(facts)
	if err != nil {
		return nil
	}
	return plan.UncooledCommunityCandidates()
}

func (d *shareDiscovery) discover(ctx context.Context) (relayplan.Candidate, relayprofile.Registration) {
	r := d.runtime
	c, ok := d.round.Discover(ctx, d.input.CommunitySeeds, d.eligible)
	if r.diagnostics.Enabled() {
		fields := networkendpoint.RelayDiagnosticFields(c.URL)
		fields["share_sequence"] = diagnostics.Uint(d.input.ShareSequence)
		fields["network_generation"] = diagnostics.Text(d.input.NetworkGeneration)
		fields["verified"] = diagnostics.Bool(ok)
		fields["canceled"] = diagnostics.Bool(ctx.Err() != nil)
		r.diagnostics.Emit(diagnostics.New("share_community_discovery", fields).At(r.now()))
	}
	if !ok {
		return relayplan.Candidate{}, relayprofile.Registration{}
	}
	return c, r.communityRegistration(c, d.scope.Origin)
}

func (d *shareDiscovery) standbys(ctx context.Context) iter.Seq[[]relayplan.Candidate] {
	return func(yield func([]relayplan.Candidate) bool) {
		r := d.runtime
		remaining := d.slots
		for candidates := range d.round.Standbys(ctx, d.eligible) {
			if d.scope.Generation != r.generation() {
				return
			}
			peers := make([]community.Relay, min(remaining, len(candidates)))
			for i := range peers {
				c := candidates[i]
				peers[i] = community.Relay{Candidate: c, Registration: r.communityRegistration(c, d.scope.Origin)}
			}
			bound := d.startup.Bind(ctx, peers)
			remaining -= len(bound)
			if r.diagnostics.Enabled() {
				r.diagnostics.Emit(diagnostics.New("share_community_standbys", diagnostics.Fields{
					"share_sequence":     diagnostics.Uint(d.input.ShareSequence),
					"network_generation": diagnostics.Text(d.input.NetworkGeneration),
					"bound":              diagnostics.Int(int64(len(bound))),
					"remaining_slots":    diagnostics.Int(int64(remaining)),
					"discovery_pending":  diagnostics.Bool(d.round.Pending()),
				}).At(r.now()))
			}
			if !yield(bound) || remaining == 0 {
				return
			}
		}
	}
}
