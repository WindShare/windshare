package relayset

import (
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/connectivity/relayplan"
)

func TestDiscoveryCannotDelayOfficialFallbackOrChangePublishedLink(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		plan := relayplan.Plan{
			Network: []relayplan.Candidate{{Source: relayplan.Official, URL: "primary"}},
			Standby: []relayplan.Candidate{{Source: relayplan.Official, URL: "backup", Canary: true}},
		}
		started, canceled := make(chan struct{}), make(chan struct{})
		startup := &SenderStartup{DiscoverCommunity: func(ctx context.Context) (relayplan.Candidate, bool) {
			close(started)
			<-ctx.Done()
			close(canceled)
			return relayplan.Candidate{URL: "late", Source: relayplan.Community, Verified: true}, true
		}}
		set, err := NewPlannedSender(t.Context(), plan, func(ctx context.Context, url string) (SenderEndpoint, error) {
			<-started
			if url == "primary" {
				return nil, errors.New("refused")
			}
			if url != "backup" {
				t.Errorf("unexpected dial after publication: %s", url)
			}
			return newEndpoint(), nil
		}, startup)
		if err != nil {
			t.Fatal(err)
		}
		defer cleanupSet(t, set)
		if err := set.WaitReady(t.Context()); err != nil {
			t.Fatal(err)
		}
		snapshot := set.FreezeRegistrations(nil)
		<-canceled
		synctest.Wait()
		if !slices.Equal(snapshot.Candidates, []string{"backup"}) || !slices.Equal(set.Registrations().Candidates, snapshot.Candidates) {
			t.Fatalf("frozen=%+v current=%+v", snapshot, set.Registrations())
		}
	})
}

func TestDiscoverySettlesBeforeRequestingUserAuthorization(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		plan := relayplan.Plan{Network: []relayplan.Candidate{{URL: "official", Source: relayplan.Official}}}
		route := pendingStartupRegistration()
		release := make(chan struct{})
		set, err := NewPlannedSender(t.Context(), plan, func(context.Context, string) (SenderEndpoint, error) {
			return route, nil
		}, &SenderStartup{DiscoverCommunity: func(ctx context.Context) (relayplan.Candidate, bool) {
			select {
			case <-release:
			case <-ctx.Done():
			}
			return relayplan.Candidate{}, false
		}})
		if err != nil {
			t.Fatal(err)
		}
		defer cleanupSet(t, set)
		<-route.observed
		route.publish(RegistrationNeedsUserAuthorization)
		synctest.Wait()
		if status := set.Status(); status.AuthorizationRequired || status.Availability.Total != 1 {
			t.Fatalf("pending discovery exposed as an endpoint or blocked on account: %+v", status)
		}
		close(release)
		synctest.Wait()
		if !set.Status().AuthorizationRequired {
			t.Fatal("exhausted discovery hid the required account action")
		}
	})
}

func TestPublicationCancelsStandbyLookupWithoutWaiting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		plan := relayplan.Plan{Network: []relayplan.Candidate{{URL: "official", Source: relayplan.Official}}}
		official := pendingStartupRegistration()
		looking, canceled := make(chan struct{}), make(chan struct{})
		startup := &SenderStartup{
			DiscoverCommunity: func(context.Context) (relayplan.Candidate, bool) {
				return relayplan.Candidate{URL: "peer", Source: relayplan.Community, Verified: true}, true
			},
			CommunityStandbys: func(ctx context.Context) []relayplan.Candidate {
				close(looking)
				<-ctx.Done()
				close(canceled)
				return []relayplan.Candidate{{URL: "late", Source: relayplan.Community, Verified: true}}
			},
		}
		set, err := NewPlannedSender(t.Context(), plan, func(_ context.Context, url string) (SenderEndpoint, error) {
			switch url {
			case "official":
				return official, nil
			case "peer":
				return nil, errors.New("refused")
			default:
				t.Errorf("started late registration at %q", url)
				return newEndpoint(), nil
			}
		}, startup)
		if err != nil {
			t.Fatal(err)
		}
		defer cleanupSet(t, set)
		<-official.observed
		<-looking
		official.publish(RegistrationAvailable)
		close(official.ready)
		if err := set.WaitReady(t.Context()); err != nil {
			t.Fatal(err)
		}
		frozen := set.FreezeRegistrations(nil)
		<-canceled
		synctest.Wait()
		if !slices.Equal(frozen.Candidates, []string{"official"}) || !slices.Equal(set.Registrations().Candidates, frozen.Candidates) {
			t.Fatalf("frozen=%+v current=%+v", frozen, set.Registrations())
		}
	})
}

func TestFullOfficialWaveYieldsToVerifiedDiscoveryBeforeRequestingLogin(t *testing.T) {
	for _, order := range []string{"discovery first", "authorization first"} {
		t.Run(order, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				plan := relayplan.Plan{Decision: relayplan.Decision{CooldownFallback: true}}
				routes := map[string]*waitingRegistration{}
				for _, url := range []string{"primary", "backup", "third", "last"} {
					plan.Network = append(plan.Network, relayplan.Candidate{
						URL: url, Source: relayplan.Official, CooldownUntil: time.Now().Add(time.Minute),
					})
					routes[url] = pendingStartupRegistration()
				}
				release := make(chan struct{})
				events := make(chan Fallback, 1)
				startup := &SenderStartup{
					DiscoverCommunity: func(ctx context.Context) (relayplan.Candidate, bool) {
						select {
						case <-release:
							return relayplan.Candidate{URL: "peer", Source: relayplan.Community, Verified: true}, true
						case <-ctx.Done():
							return relayplan.Candidate{}, false
						}
					},
					ObserveFallback: func(event Fallback) { events <- event },
				}
				set, err := NewPlannedSender(t.Context(), plan, func(_ context.Context, url string) (SenderEndpoint, error) {
					if url == "peer" {
						return newEndpoint(), nil
					}
					return routes[url], nil
				}, startup)
				if err != nil {
					t.Fatal(err)
				}
				defer cleanupSet(t, set)
				set.ObserveStatus(func(status SenderStatus) {
					if status.AuthorizationRequired || status.Availability.Total > relayplan.MaximumNetworkCandidates {
						t.Errorf("unexpected intermediate status: %+v", status)
					}
				})
				if order == "discovery first" {
					close(release)
				}
				synctest.Wait()
				routes["primary"].publish(RegistrationWaitingAuthorization)
				for _, url := range []string{"backup", "third", "last"} {
					routes[url].publish(RegistrationNeedsUserAuthorization)
				}
				synctest.Wait()
				if !slices.Contains(set.Registrations().Candidates, "last") {
					t.Fatal("retired a route during automatic account setup")
				}
				routes["primary"].publish(RegistrationNeedsUserAuthorization)
				if order == "authorization first" {
					close(release)
				}
				synctest.Wait()
				got := set.FreezeRegistrations(nil)
				if set.ReadyRelayURL() != "peer" || !slices.Equal(got.Candidates, []string{"backup", "peer", "primary", "third"}) {
					t.Fatalf("ready=%q frozen=%+v", set.ReadyRelayURL(), got)
				}
				if event := waitValue(t, events); event.Reason != FallbackReasonOfficialAuthWait || !slices.Equal(event.Next, []string{"peer"}) {
					t.Fatalf("unexpected promotion: %+v", event)
				}
			})
		})
	}
}

func TestDiscoveryUsesLastSlotWithoutDisplacingConfiguredRoutes(t *testing.T) {
	for _, deferred := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			official := relayplan.Candidate{URL: "official", Source: relayplan.Official}
			if deferred {
				official.ServerRetryAt = time.Now().Add(time.Hour)
			}
			plan := relayplan.Plan{Network: []relayplan.Candidate{official}}
			for i := range MaximumEndpoints - 1 {
				plan.Configured = append(plan.Configured, relayplan.Candidate{URL: string(rune('a' + i)), Source: relayplan.Configured})
			}
			route := pendingStartupRegistration()
			release := make(chan struct{})
			set, err := NewPlannedSender(t.Context(), plan, func(ctx context.Context, url string) (SenderEndpoint, error) {
				switch url {
				case "community":
					return newEndpoint(), nil
				case "official":
					return route, nil
				default:
					return pendingStartupRegistration(), nil
				}
			}, &SenderStartup{DiscoverCommunity: func(context.Context) (relayplan.Candidate, bool) {
				<-release
				return relayplan.Candidate{URL: "community", Source: relayplan.Community, Verified: true}, true
			}})
			if err != nil {
				t.Fatal(err)
			}
			defer cleanupSet(t, set)
			if !deferred {
				<-route.observed
			}
			close(release)
			synctest.Wait()
			if !deferred {
				if set.ReadyRelayURL() != "" {
					t.Fatal("displaced a pending official handshake")
				}
				route.publish(RegistrationNeedsUserAuthorization)
				synctest.Wait()
				if !slices.Contains(set.Registrations().Candidates, "official") {
					t.Fatal("displaced the only official route that could resume after login")
				}
				route.publish(RegistrationRetrying)
			}
			if err := set.WaitReady(t.Context()); err != nil {
				t.Fatal(err)
			}
			got := set.FreezeRegistrations(nil)
			if len(got.Candidates) != MaximumEndpoints || slices.Contains(got.Candidates, "official") || set.ReadyRelayURL() != "community" {
				t.Fatalf("deferred=%v: %+v", deferred, got)
			}
		})
	}
}
