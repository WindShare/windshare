package networkruntime

import (
	"context"
	"slices"

	"github.com/windshare/windshare/connectivity/relayplan"
	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/engine/internal/community"
	"github.com/windshare/windshare/engine/relayprofile"
)

func (s Selection) SenderStartup(admissions *relayset.NetworkAdmissions, sink diagnostics.Sink) *relayset.SenderStartup {
	startup := &relayset.SenderStartup{}
	if s.Discovery != nil {
		startup.DiscoverCommunity = func(ctx context.Context) (relayplan.Candidate, bool) {
			c, ok := s.Discovery.Resolve(ctx)
			if ok {
				admissions.BindCommunity(c)
			}
			return c, ok
		}
		startup.CommunityStandbys = func(ctx context.Context) []relayplan.Candidate {
			peers := s.Discovery.ResolveStandbys(ctx)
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

func (r *Runtime) startupDiscovery(input relayplan.Input, scope community.Scope, initial relayplan.Plan) *community.Startup {
	seeds := initial.DiscoverySeeds
	if len(seeds) == 0 {
		return nil
	}
	// A scheduled retry still owns its identity if cooldown expires mid-lookup.
	// Exclude it before ranking so it cannot crowd out a new referral.
	scheduled := initial.NetworkCandidates()
	alreadyScheduled := func(peer relayplan.Candidate) bool {
		return slices.ContainsFunc(scheduled, func(c relayplan.Candidate) bool { return c.Identity == peer.Identity })
	}
	// Keep the original directory (including disabled identities), configured
	// routes and sequence. Only community facts can change during this race.
	input.CommunitySeeds = seeds
	eligible := func(exclude func(relayplan.Candidate) bool) []relayplan.Candidate {
		facts := input
		facts.Community = slices.DeleteFunc(r.community.Candidates(scope), exclude)
		if len(facts.Community) == 0 {
			return nil
		}
		facts.Now = r.now()
		facts.Observations = r.health.Snapshot(scope.Generation, facts.Now)
		plan, err := relayplan.Build(facts)
		if err != nil {
			return nil
		}
		return plan.UncooledCommunityCandidates()
	}
	lookup := func(ctx context.Context) (relayplan.Candidate, relayprofile.Registration) {
		c, ok := r.community.Discover(ctx, scope, seeds, func() []relayplan.Candidate {
			return eligible(alreadyScheduled)
		})
		if r.diagnostics.Enabled() {
			r.diagnostics.Emit(diagnostics.New("share_community_discovery", diagnostics.Fields{
				"share_sequence":     diagnostics.Uint(input.ShareSequence),
				"network_generation": diagnostics.Text(input.NetworkGeneration),
				"verified":           diagnostics.Bool(ok),
				"canceled":           diagnostics.Bool(ctx.Err() != nil),
				"endpoint":           diagnostics.Text(c.URL),
			}).At(r.now()))
		}
		if !ok {
			return relayplan.Candidate{}, relayprofile.Registration{}
		}
		return c, r.communityRegistration(c, scope.Origin)
	}
	// Re-read the verified pool only when the first referral yields. Sibling
	// probes may have finished during registration. Never run discovery again.
	standbys := func(first relayplan.Candidate) []community.Relay {
		limit := min(relayplan.TargetNetworkRegistrations, relayplan.MaximumEndpoints-len(initial.Configured))
		// Filter before ranking: with one free slot, the failed referral
		// could otherwise occupy the entire standby wave again.
		candidates := eligible(func(c relayplan.Candidate) bool {
			return !c.Verified || c.Identity == first.Identity || alreadyScheduled(c)
		})
		peers := make([]community.Relay, min(limit, len(candidates)))
		for i := range peers {
			c := candidates[i]
			peers[i] = community.Relay{Candidate: c, Registration: r.communityRegistration(c, scope.Origin)}
		}
		return peers
	}
	return &community.Startup{Lookup: lookup, Standbys: standbys}
}
