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

func (r *Runtime) startupDiscovery(input relayplan.Input, scope community.Scope, seeds []string) *community.Startup {
	if len(seeds) == 0 {
		return nil
	}
	// Keep the original directory (including disabled identities), configured
	// routes and sequence. Only community facts can change during this race.
	input.CommunitySeeds = seeds
	eligible := func() []relayplan.Candidate {
		facts := input
		facts.Community = r.community.Candidates(scope)
		if len(facts.Community) == 0 {
			return nil
		}
		facts.Now = r.now()
		facts.Observations = r.health.Snapshot(scope.Generation, facts.Now)
		plan, err := relayplan.Build(facts)
		if err != nil {
			return nil
		}
		return slices.DeleteFunc(plan.NetworkCandidates(), func(c relayplan.Candidate) bool {
			return c.Source != relayplan.Community
		})
	}
	return &community.Startup{Lookup: func(ctx context.Context) (relayplan.Candidate, relayprofile.Registration) {
		c, ok := r.community.Discover(ctx, scope, seeds, eligible)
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
		return c, r.communityRegistration(c, scope)
	}}
}
