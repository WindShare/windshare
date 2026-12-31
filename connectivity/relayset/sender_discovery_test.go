package relayset

import (
	"context"
	"errors"
	"iter"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/connectivity/relayplan"
	"github.com/windshare/windshare/transport/relayv2"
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
		if status := set.Status(); status.Authorization != NoAuthorizationAction || status.Availability.Total != 1 {
			t.Fatalf("pending discovery exposed as an endpoint or blocked on account: %+v", status)
		}
		close(release)
		synctest.Wait()
		if set.Status().Authorization != AuthorizationRequired {
			t.Fatal("exhausted discovery hid the required account action")
		}
	})
}

func delayedCommunityStandby(release <-chan struct{}) *SenderStartup {
	return &SenderStartup{CommunityStandbys: func(ctx context.Context) iter.Seq[[]relayplan.Candidate] {
		return func(yield func([]relayplan.Candidate) bool) {
			if !yield(nil) {
				return
			}
			select {
			case <-ctx.Done():
			case <-release:
				yield([]relayplan.Candidate{{URL: "late", Source: relayplan.Community, Verified: true}})
			}
		}
	}}
}

func TestCommunityReserveDuringOfficialWait(t *testing.T) {
	for _, tc := range []struct {
		name  string
		state RegistrationState
	}{
		{"deferred", RegistrationDeferred},
		{"server backoff", RegistrationRetryAfter},
		{"waiting for authorization", RegistrationWaitingAuthorization},
		{"login required", RegistrationNeedsUserAuthorization},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				route := pendingStartupRegistration()
				plan := relayplan.Plan{Network: []relayplan.Candidate{{URL: "official", Source: relayplan.Official}}}
				release := make(chan struct{})
				set, err := NewPlannedSender(t.Context(), plan, func(_ context.Context, url string) (SenderEndpoint, error) {
					if url == "official" {
						return route, nil
					}
					return newEndpoint(), nil
				}, delayedCommunityStandby(release))
				if err != nil {
					t.Fatal(err)
				}
				defer cleanupSet(t, set)
				<-route.observed
				route.publish(tc.state)
				synctest.Wait()
				want := NoAuthorizationAction
				if tc.state == RegistrationNeedsUserAuthorization {
					want = AuthorizationOptional
				}
				if set.Status().Authorization != want {
					t.Fatalf("unexpected authorization while awaiting a proof: %+v", set.Status())
				}
				close(release)
				synctest.Wait()
				if set.ReadyRelayURL() != "late" || set.Status().Authorization != NoAuthorizationAction {
					t.Fatalf("winner=%q status=%+v", set.ReadyRelayURL(), set.Status())
				}
			})
		})
	}
}

func TestOfficialFailureDoesNotProbeDuringCommunityHandshake(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		plan := relayplan.Plan{Network: []relayplan.Candidate{{URL: "official", Source: relayplan.Official}}}
		official, peer := pendingStartupRegistration(), pendingStartupRegistration()
		startup := &SenderStartup{
			DiscoverCommunity: func(context.Context) (relayplan.Candidate, bool) {
				return relayplan.Candidate{URL: "peer", Source: relayplan.Community, Verified: true}, true
			},
			CommunityStandbys: func(context.Context) iter.Seq[[]relayplan.Candidate] {
				t.Error("a second seed could start a cold probe during the first peer's handshake")
				return func(func([]relayplan.Candidate) bool) {}
			},
		}
		set, err := NewPlannedSender(t.Context(), plan, func(_ context.Context, url string) (SenderEndpoint, error) {
			if url == "official" {
				return official, nil
			}
			return peer, nil
		}, startup)
		if err != nil {
			t.Fatal(err)
		}
		defer cleanupSet(t, set)
		<-official.observed
		<-peer.observed
		official.publish(RegistrationRetrying)
		synctest.Wait()
		peer.publish(RegistrationAvailable)
		close(peer.ready)
		if err := set.WaitReady(t.Context()); err != nil || set.ReadyRelayURL() != "peer" {
			t.Fatalf("winner=%q err=%v", set.ReadyRelayURL(), err)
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
			CommunityStandbys: func(ctx context.Context) iter.Seq[[]relayplan.Candidate] {
				return func(yield func([]relayplan.Candidate) bool) {
					if !yield(nil) {
						return
					}
					close(looking)
					<-ctx.Done()
					close(canceled)
					yield([]relayplan.Candidate{{URL: "late", Source: relayplan.Community, Verified: true}})
				}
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

func TestLateStandbyDoesNotHideLoginOrReplaceAResumedRoute(t *testing.T) {
	for _, resume := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			official, cached := pendingStartupRegistration(), pendingStartupRegistration()
			plan := relayplan.Plan{Network: []relayplan.Candidate{
				{URL: "official", Source: relayplan.Official},
				{URL: "cached", Source: relayplan.Community, Verified: true},
			}}
			release := make(chan struct{})
			set, err := NewPlannedSender(t.Context(), plan, func(_ context.Context, url string) (SenderEndpoint, error) {
				switch url {
				case "official":
					return official, nil
				case "cached":
					return rejectingRegistration{cached}, nil
				default:
					return newEndpoint(), nil
				}
			}, delayedCommunityStandby(release))
			if err != nil {
				t.Fatal(err)
			}
			defer cleanupSet(t, set)
			<-official.observed
			<-cached.observed
			if resume {
				cached.publish(RegistrationDeferred)
				synctest.Wait()
				cached.publish(RegistrationPending)
				close(release)
				synctest.Wait()
				if slices.Contains(set.Registrations().Candidates, "late") {
					t.Fatal("late proof displaced a live handshake")
				}
				official.publish(RegistrationNeedsUserAuthorization)
				cached.publish(RegistrationRetrying)
			} else {
				official.publish(RegistrationNeedsUserAuthorization)
				cached.publish(RegistrationRetrying)
				synctest.Wait()
				if set.Status().Authorization != AuthorizationOptional {
					t.Fatal("retrying a cached peer should offer login without requiring it")
				}
				close(cached.ready)
				synctest.Wait()
				if set.Status().Authorization != AuthorizationOptional {
					t.Fatal("a pending proof should permit login without requiring it")
				}
				close(release)
			}
			synctest.Wait()
			if set.ReadyRelayURL() != "late" || set.Status().Authorization != NoAuthorizationAction {
				t.Fatalf("resume=%v winner=%s status=%+v", resume, set.ReadyRelayURL(), set.Status())
			}
		})
	}
}

func TestLoginAlongsideIndependentStartupRetries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		plan := relayplan.Plan{Network: []relayplan.Candidate{
			{URL: "official", Source: relayplan.Official},
			{URL: "limited", Identity: "limited", Source: relayplan.Community},
			{URL: "other", Identity: "other", Source: relayplan.Community},
		}}
		official, limited, other := pendingStartupRegistration(), pendingStartupRegistration(), pendingStartupRegistration()
		routes := map[string]*waitingRegistration{"official": official, "limited": limited, "other": other}
		deadlines := map[string]time.Time{"limited": time.Now().Add(time.Minute)}
		a := NewNetworkAdmissions(plan, nil, func(id string) time.Time { return deadlines[id] })
		set, err := NewPlannedSender(t.Context(), plan, func(_ context.Context, url string) (SenderEndpoint, error) {
			return routes[url], nil
		}, &SenderStartup{Admissions: a})
		if err != nil {
			t.Fatal(err)
		}
		defer cleanupSet(t, set)
		synctest.Wait()
		check := func(action AuthorizationAction, at time.Time) {
			t.Helper()
			if got := set.Status(); got.Authorization != action || !got.StartupRetryAt.Equal(at) {
				t.Fatalf("want action %v and deadline %v, got %+v", action, at, got)
			}
		}
		official.publish(RegistrationNeedsUserAuthorization)
		limited.publish(RegistrationRetryAfter)
		check(NoAuthorizationAction, time.Time{})
		other.publish(RegistrationRetrying)
		check(AuthorizationOptional, time.Time{})
		other.publish(RegistrationPending)
		check(AuthorizationOptional, time.Time{})
		deadlines["other"] = time.Now().Add(3 * time.Second)
		other.publish(RegistrationRetryAfter)
		check(AuthorizationOptional, deadlines["other"])
		official.publish(RegistrationAvailable)
		check(NoAuthorizationAction, time.Time{})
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
					if status.Authorization != NoAuthorizationAction || status.Availability.Total > relayplan.MaximumNetworkCandidates {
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

func fullDiscoveryPlan(network ...relayplan.Candidate) relayplan.Plan {
	plan := relayplan.Plan{Network: network}
	for i := range MaximumEndpoints - len(network) {
		plan.Configured = append(plan.Configured, relayplan.Candidate{URL: string(rune('a' + i)), Source: relayplan.Configured})
	}
	return plan
}

func TestDiscoveryUsesLastSlotWithoutDisplacingConfiguredRoutes(t *testing.T) {
	for _, order := range []string{"login", "discovery first", "deferral first", "community wait"} {
		t.Run(order, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				initial := relayplan.Candidate{URL: "initial", Source: relayplan.Official}
				var network []relayplan.Candidate
				switch order {
				case "community wait":
					initial.Source, initial.Verified = relayplan.Community, true
					initial.ServerRetryAt = time.Now().Add(time.Hour)
				case "discovery first", "deferral first":
					network = append(network, relayplan.Candidate{URL: "pending", Source: relayplan.Official})
					initial.ServerRetryAt = time.Now().Add(time.Hour)
				}
				plan := fullDiscoveryPlan(append(network, initial)...)
				route := pendingStartupRegistration()
				release := make(chan struct{})
				set, err := NewPlannedSender(t.Context(), plan, func(_ context.Context, url string) (SenderEndpoint, error) {
					switch url {
					case "community":
						return newEndpoint(), nil
					case initial.URL:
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
				<-route.observed
				if order == "deferral first" || order == "community wait" {
					route.publish(RegistrationDeferred)
				}
				close(release)
				synctest.Wait()
				switch order {
				case "login":
					if set.ReadyRelayURL() != "" {
						t.Fatal("displaced a pending official handshake")
					}
					route.publish(RegistrationNeedsUserAuthorization)
					synctest.Wait()
					if !slices.Contains(set.Registrations().Candidates, initial.URL) {
						t.Fatal("displaced the only official route that could resume after login")
					}
					route.publish(RegistrationRetrying)
				case "discovery first":
					route.publish(RegistrationDeferred)
				}
				synctest.Wait()
				got := set.FreezeRegistrations(nil)
				if len(got.Candidates) != MaximumEndpoints || slices.Contains(got.Candidates, initial.URL) || set.ReadyRelayURL() != "community" {
					t.Fatalf("ready=%q, registrations=%+v", set.ReadyRelayURL(), got)
				}
			})
		})
	}
}

func TestDiscoveryCannotDelayLastSlotRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const retryDelay = time.Second
		start := time.Now()
		official := relayplan.Candidate{URL: "https://official.example", Source: relayplan.Official, ServerRetryAt: start.Add(retryDelay)}
		plan := fullDiscoveryPlan(official)
		admissions := NewNetworkAdmissions(plan, nil, nil)
		startup := &SenderStartup{Admissions: admissions, DiscoverCommunity: func(ctx context.Context) (relayplan.Candidate, bool) {
			<-ctx.Done()
			return relayplan.Candidate{URL: "late", Source: relayplan.Community, Verified: true}, true
		}}
		set, err := NewPlannedSender(t.Context(), plan, func(_ context.Context, url string) (SenderEndpoint, error) {
			if url != official.URL {
				return pendingStartupRegistration(), nil
			}
			cfg := newSenderRelayTestConfig(t, nil, &senderRelayTestDialer{
				dial: func(context.Context, relayv2.SenderConfig) (SenderConnection, error) {
					if time.Since(start) != retryDelay {
						t.Errorf("unexpected official retry at %v", time.Since(start))
					}
					return blockingTestConnection(), nil
				},
			}, nil)
			cfg.Candidate.PublicURL, cfg.Attempts = url, admissions.Control(url)
			return NewSenderLifecycle(cfg)
		}, startup)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			set.StopRecovery()
			set.workers.Wait()
		}()
		time.Sleep(retryDelay)
		synctest.Wait()
		got := set.FreezeRegistrations(nil)
		if set.ReadyRelayURL() != official.URL || !slices.Equal(got.Admitted, []string{official.URL}) || slices.Contains(got.Candidates, "late") {
			t.Fatalf("ready=%q, registrations=%+v", set.ReadyRelayURL(), got)
		}
	})
}
