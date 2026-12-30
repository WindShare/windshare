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
	pending   community.RelayChecks
	startup   community.Startup
}

func (r *Runtime) startupDiscovery(input relayplan.Input, scope community.Scope, initial relayplan.Plan) *community.Startup {
	input.CommunitySeeds = initial.DiscoverySeeds
	d := &shareDiscovery{runtime: r, input: input, scope: scope, scheduled: initial.NetworkCandidates(), slots: initial.CommunityStandbySlots()}
	if len(input.CommunitySeeds) > 0 {
		d.startup.Lookup = d.discover
	} else {
		if d.slots == 0 || !slices.ContainsFunc(d.scheduled, func(c relayplan.Candidate) bool { return c.Source == relayplan.Community }) {
			return nil
		}
		d.pending = r.community.PendingRelays(scope)
		for _, c := range d.scheduled {
			delete(d.pending, c.Identity)
		}
		if len(d.pending) == 0 {
			return nil
		}
	}
	d.startup.Standbys = d.standbys
	return &d.startup
}

func (d *shareDiscovery) eligible(exclude func(relayplan.Candidate) bool) []relayplan.Candidate {
	r := d.runtime
	facts := d.input
	facts.Community = slices.DeleteFunc(r.community.Candidates(d.scope), func(c relayplan.Candidate) bool {
		// A scheduled retry owns its identity even when its deadline expires.
		// Filter before ranking so it cannot occupy the only standby slot.
		return (exclude != nil && exclude(c)) || d.startup.Resolved(c.URL) != nil || slices.ContainsFunc(d.scheduled, func(peer relayplan.Candidate) bool {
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

// Neither a configured or disabled identity nor a cooling route should keep
// startup alive just because another share is checking it.
func (d *shareDiscovery) pruneChecks() {
	if len(d.pending) == 0 {
		return
	}
	eligible := d.eligible(func(c relayplan.Candidate) bool { return d.pending[c.Identity] == nil })
	for identity := range d.pending {
		if !slices.ContainsFunc(eligible, func(c relayplan.Candidate) bool { return c.Identity == identity }) {
			delete(d.pending, identity)
		}
	}
}

func (d *shareDiscovery) discover(ctx context.Context) (relayplan.Candidate, relayprofile.Registration) {
	r := d.runtime
	c, ok := r.community.Discover(ctx, d.scope, d.input.CommunitySeeds, func() []relayplan.Candidate {
		return d.eligible(nil)
	})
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
	d.pending = r.community.PendingRelays(d.scope)
	delete(d.pending, c.Identity)
	return c, r.communityRegistration(c, d.scope.Origin)
}

func (d *shareDiscovery) standbys(ctx context.Context) iter.Seq[[]relayplan.Candidate] {
	return func(yield func([]relayplan.Candidate) bool) {
		r := d.runtime
		remaining := d.slots
		d.pruneChecks()
		// The first read covers proofs completed during registration. Later
		// reads are restricted to the checks captured by this startup.
		var completed []string
		for ctx.Err() == nil && d.scope.Generation == r.generation() {
			candidates := d.eligible(func(c relayplan.Candidate) bool {
				if !c.Verified {
					return true
				}
				if len(completed) > 0 {
					return !slices.Contains(completed, c.Identity)
				}
				return len(d.input.CommunitySeeds) == 0 && d.pending[c.Identity] == nil
			})
			peers := make([]community.Relay, min(remaining, len(candidates)))
			for i := range peers {
				c := candidates[i]
				delete(d.pending, c.Identity)
				peers[i] = community.Relay{Candidate: c, Registration: r.communityRegistration(c, d.scope.Origin)}
			}
			remaining -= len(peers)
			if !yield(d.startup.Bind(ctx, peers)) || remaining == 0 {
				return
			}
			completed = r.community.NextVerified(ctx, d.pending)
			if len(completed) == 0 {
				return
			}
		}
	}
}
