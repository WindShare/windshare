package relayset

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"testing/synctest"

	"github.com/windshare/windshare/connectivity/relayplan"
	"github.com/windshare/windshare/core/nodedirectory"
)

const slotOfficial = "https://official.example"

func planWithLastNetworkSlot(t *testing.T, cached ...relayplan.Candidate) relayplan.Plan {
	t.Helper()
	input := relayplan.Input{ReservedSlots: 1, Community: cached}
	if len(cached) == 0 {
		input.CommunitySeeds = []string{"https://seed.example"}
	}
	for i := range MaximumEndpoints - input.ReservedSlots - 1 {
		input.Configured = append(input.Configured, fmt.Sprintf("https://own%d.example", i))
	}
	input.Directory.Nodes = []nodedirectory.Node{{
		Relay: slotOfficial, Alias: "a1", Roles: []string{"relay"}, Zone: "global", Status: nodedirectory.Active,
	}}
	plan, err := relayplan.Build(input)
	if err != nil || len(plan.Network) != 1 || plan.Network[0].URL != slotOfficial {
		t.Fatalf("expected a single official route at startup: %+v, %v", plan.Network, err)
	}
	return plan
}

func TestPausedSelectionKeepsItsSlotDuringCommunityFallback(t *testing.T) {
	peer := relayplan.Candidate{URL: "https://community.example", Source: relayplan.Community, Verified: true}
	for _, tc := range []struct {
		name string
		plan relayplan.Plan
	}{
		{"standby", planWithLastNetworkSlot(t, peer)},
		{"discovery", planWithLastNetworkSlot(t)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				startup := &SenderStartup{}
				if len(tc.plan.DiscoverySeeds) > 0 {
					startup.DiscoverCommunity = func(context.Context) (relayplan.Candidate, bool) {
						return peer, true
					}
				}
				primary := pendingStartupRegistration()
				set, err := NewPlannedSender(t.Context(), tc.plan, func(_ context.Context, url string) (SenderEndpoint, error) {
					switch url {
					case slotOfficial:
						return primary, nil
					case peer.URL:
						return newEndpoint(), nil
					default:
						return pendingStartupRegistration(), nil
					}
				}, startup)
				if err != nil {
					t.Fatal(err)
				}
				defer cleanupSet(t, set)
				<-primary.observed
				primary.publish(RegistrationWaitingAuthorization)
				synctest.Wait()
				if got := set.Registrations().Candidates; slices.Contains(got, peer.URL) || !slices.Contains(got, slotOfficial) {
					t.Fatalf("community used a paused slot or displaced the last login route: %v", got)
				}
				primary.publish(RegistrationRetrying)
				synctest.Wait()
				got := set.FreezeRegistrations(nil)
				if set.ReadyRelayURL() != peer.URL || slices.Contains(got.Candidates, slotOfficial) ||
					len(got.Candidates) != len(tc.plan.Configured)+1 {
					t.Fatalf("community did not reuse the failed route's slot: %+v", got)
				}
			})
		})
	}
}

func TestPausedSelectionLimitsConcurrentNetworkAdmissions(t *testing.T) {
	plan := planWithLastNetworkSlot(t)
	admissions := NewNetworkAdmissions(plan, nil, nil)
	peer := relayplan.Candidate{URL: "https://community.example", Source: relayplan.Community, Verified: true}
	admissions.BindCommunity(peer)

	// Both handshakes can start before either claims the last slot.
	first, err := admissions.Control(peer.URL).Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer first.Release()
	second, err := admissions.Control(slotOfficial).Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer second.Release()
	if !first.Admit() || second.Admit() {
		t.Fatal("expected exactly one network admission")
	}
}
