package relayset

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/connectivity/relayplan"
)

func TestCommunityFallbackReachesIPWithinOriginalProbeBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const ip = "https://8.8.8.8"
		var in relayplan.Input
		for _, url := range []string{"https://a.example", "https://b.example", "https://c.example", "https://d.example", ip} {
			in.Community = append(in.Community, relayplan.Candidate{URL: url, Source: relayplan.Community})
		}
		plan, err := relayplan.Build(in)
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		checks := make(chan string, len(in.Community))
		set, err := NewPlannedSender(t.Context(), plan, func(_ context.Context, url string) (SenderEndpoint, error) {
			checks <- url
			switch url {
			case ip:
				return newEndpoint(), nil
			case in.Community[2].URL, in.Community[3].URL:
				time.Sleep(4 * time.Second)
			}
			return nil, context.DeadlineExceeded
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer cleanupSet(t, set)
		if err := set.WaitReady(t.Context()); err != nil {
			t.Fatal(err)
		}
		if len(checks) != relayplan.TargetNetworkRegistrations+1 || !time.Now().Equal(start) || set.ReadyRelayURL() != ip {
			t.Fatalf("checks=%d elapsed=%v winner=%s", len(checks), time.Since(start), set.ReadyRelayURL())
		}
	})
}

func TestCommunityReserveUsesOnlySpareFallbackSlots(t *testing.T) {
	for _, winner := range []string{"https://8.8.8.8", "https://c.example"} {
		t.Run(winner, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var in relayplan.Input
				for _, url := range []string{"https://a.example", "https://b.example", "https://c.example", "https://d.example", "https://8.8.8.8"} {
					in.Community = append(in.Community, relayplan.Candidate{URL: url, Source: relayplan.Community, Verified: true})
				}
				plan, err := relayplan.Build(in)
				if err != nil {
					t.Fatal(err)
				}
				a, b := pendingStartupRegistration(), pendingStartupRegistration()
				set, err := NewPlannedSender(t.Context(), plan, func(_ context.Context, url string) (SenderEndpoint, error) {
					switch url {
					case in.Community[0].URL:
						return a, nil
					case in.Community[1].URL:
						return b, nil
					case winner:
						return newEndpoint(), nil
					default:
						return pendingStartupRegistration(), nil
					}
				}, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer cleanupSet(t, set)
				<-a.observed
				<-b.observed
				a.publish(RegistrationDeferred)
				b.publish(RegistrationRetrying)
				synctest.Wait()
				got := set.FreezeRegistrations(nil)
				want := []string{in.Community[4].URL, in.Community[0].URL, in.Community[1].URL, in.Community[2].URL}
				if set.ReadyRelayURL() != winner || !slices.Equal(got.Candidates, want) {
					t.Fatalf("winner=%s frozen=%+v, want %s with %v", set.ReadyRelayURL(), got, winner, want)
				}
			})
		})
	}
}

func TestOfficialFallbackDuringSupplementalCommunityAttempt(t *testing.T) {
	const probeTimeout = 4 * time.Second
	for _, tc := range []struct {
		name      string
		backup    relayplan.Candidate
		verified  bool
		wantDelay time.Duration
	}{
		{name: "other zone", backup: relayplan.Candidate{Source: relayplan.Official, Zone: "cn"}},
		{name: "canary", backup: relayplan.Candidate{Source: relayplan.Official, Canary: true}},
		{name: "slow verified registration", backup: relayplan.Candidate{Source: relayplan.Official}, verified: true},
		{name: "deferred official", backup: relayplan.Candidate{Source: relayplan.Official, ServerRetryAt: time.Now().Add(time.Minute)}, wantDelay: probeTimeout},
		{name: "another community", backup: relayplan.Candidate{Source: relayplan.Community}, wantDelay: probeTimeout},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tc.backup.URL = "backup"
				plan := relayplan.Plan{
					Network: []relayplan.Candidate{
						{URL: "a", Source: relayplan.Official, Zone: "global"},
						{URL: "b", Source: relayplan.Official, Zone: "global"},
						{URL: "community", Source: relayplan.Community, Verified: tc.verified},
					},
					Standby: []relayplan.Candidate{tc.backup},
				}
				start := time.Now()
				set, err := NewPlannedSender(t.Context(), plan, func(ctx context.Context, url string) (SenderEndpoint, error) {
					switch url {
					case "backup":
						return newEndpoint(), nil
					case "community":
						select {
						case <-ctx.Done():
							return nil, ctx.Err()
						case <-time.After(probeTimeout):
							return nil, context.DeadlineExceeded
						}
					default:
						return nil, errors.New("unavailable")
					}
				}, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer cleanupSet(t, set)
				if err := set.WaitReady(t.Context()); err != nil {
					t.Fatal(err)
				}
				if elapsed := time.Since(start); elapsed != tc.wantDelay || set.ReadyRelayURL() != "backup" {
					t.Fatalf("ready via %q after %v", set.ReadyRelayURL(), elapsed)
				}
			})
		})
	}
}

func TestOfficialFallbackPreservesCommunityAndRetriesAcrossPartialWaves(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		plan := relayplan.Plan{
			Network: []relayplan.Candidate{
				{URL: "a", Source: relayplan.Official},
				{URL: "b", Source: relayplan.Official},
				{URL: "community", Source: relayplan.Community},
			},
			Standby: []relayplan.Candidate{
				{URL: "first", Source: relayplan.Official, Canary: true},
				{URL: "second", Source: relayplan.Official, Canary: true},
				{URL: "extra", Source: relayplan.Community},
			},
		}
		a, b := pendingStartupRegistration(), pendingStartupRegistration()
		verified := make(chan struct{})
		rejectFirst := make(chan struct{})
		events := make(chan Fallback, len(plan.Standby))
		set, err := NewPlannedSender(t.Context(), plan, func(ctx context.Context, url string) (SenderEndpoint, error) {
			switch url {
			case "a":
				return a, nil
			case "b":
				return b, nil
			case "first":
				select {
				case <-rejectFirst:
					return nil, errors.New("unavailable")
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			case "community":
				select {
				case <-verified:
					return newEndpoint(), nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			default:
				return nil, errors.New("unavailable")
			}
		}, &SenderStartup{ObserveFallback: func(event Fallback) { events <- event }})
		if err != nil {
			t.Fatal(err)
		}
		defer cleanupSet(t, set)
		synctest.Wait()
		a.publish(RegistrationRetrying)
		synctest.Wait()
		if len(events) != 0 {
			t.Fatal("promoted a canary while another official registration was pending")
		}
		b.publish(RegistrationRetrying)
		for _, want := range []string{"first", "second"} {
			synctest.Wait()
			event := waitValue(t, events)
			if event.Reason != FallbackReasonWaveFallback || !slices.Equal(event.Next, []string{want}) {
				t.Fatalf("expected only %q to use the spare slot, got %+v", want, event)
			}
			if want == "first" {
				close(rejectFirst)
			}
		}
		if got := set.Registrations().Candidates; !slices.Equal(got, []string{"a", "b", "community"}) || len(events) != 0 {
			t.Fatalf("lost a viable route or advanced the community wave early: %+v, events=%d", got, len(events))
		}
		close(verified)
		if err := set.WaitReady(t.Context()); err != nil || set.ReadyRelayURL() != "community" {
			t.Fatalf("community could not publish: %v, %q", err, set.ReadyRelayURL())
		}
	})
}

func pendingStartupRegistration() *waitingRegistration {
	return &waitingRegistration{endpoint: newEndpoint(), ready: make(chan struct{}), observed: make(chan struct{})}
}

func TestFullNetworkPreservesLoginAfterCommunityAttempt(t *testing.T) {
	for _, outcome := range []string{"unverified", "deferred", "refused", "retrying"} {
		t.Run(outcome, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				peer := relayplan.Candidate{URL: "peer", Source: relayplan.Community, Verified: outcome != "unverified"}
				if outcome == "deferred" {
					peer.ServerRetryAt = time.Now().Add(time.Minute)
				}
				plan := relayplan.Plan{
					Network: []relayplan.Candidate{{URL: "a", Source: relayplan.Official}, {URL: "b", Source: relayplan.Official}},
					Standby: []relayplan.Candidate{peer},
				}
				for i := range MaximumEndpoints - len(plan.Network) {
					plan.Configured = append(plan.Configured, relayplan.Candidate{URL: fmt.Sprintf("own-%d", i), Source: relayplan.Configured})
				}
				a, b, community := pendingStartupRegistration(), pendingStartupRegistration(), pendingStartupRegistration()
				set, err := NewPlannedSender(t.Context(), plan, func(_ context.Context, url string) (SenderEndpoint, error) {
					switch url {
					case "a":
						return a, nil
					case "b":
						return b, nil
					case "peer":
						if outcome == "refused" {
							return nil, errors.New("registration refused")
						}
						return community, nil
					default:
						return nil, errors.New("configured relay unavailable")
					}
				}, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer cleanupSet(t, set)
				synctest.Wait()
				a.publish(RegistrationNeedsUserAuthorization)
				b.publish(RegistrationNeedsUserAuthorization)
				synctest.Wait()
				if outcome == "retrying" {
					if set.Status().AuthorizationRequired || !slices.Contains(set.Registrations().Candidates, "peer") {
						t.Fatalf("login requested before community attempt: %+v", set.Registrations())
					}
					community.publish(RegistrationRetrying)
					synctest.Wait()
				}
				want := []string{"a"}
				if outcome == "unverified" || outcome == "deferred" {
					want = append(want, "b")
				}
				if !set.Status().AuthorizationRequired || !slices.Equal(set.Registrations().Candidates, want) {
					t.Fatalf("status=%+v registrations=%+v", set.Status(), set.Registrations())
				}
				a.publish(RegistrationAvailable)
				close(a.ready)
				synctest.Wait()
				if set.ReadyRelayURL() != "a" || set.Status().AuthorizationRequired {
					t.Fatalf("original route did not resume after login: %+v", set.Status())
				}
			})
		})
	}
}

type rejectingRegistration struct{ *waitingRegistration }

func (e rejectingRegistration) WaitReady(ctx context.Context) error {
	if err := e.waitingRegistration.WaitReady(ctx); err != nil {
		return err
	}
	return errors.New("rejected after retry")
}

func TestOfficialFallbackRechecksSlotsWhenRetryEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		plan := relayplan.Plan{
			Network: []relayplan.Candidate{
				{URL: "a", Source: relayplan.Official},
				{URL: "b", Source: relayplan.Official},
				{URL: "community", Source: relayplan.Community},
			},
			Standby: []relayplan.Candidate{{URL: "backup", Source: relayplan.Official, Canary: true}},
		}
		for i := range MaximumEndpoints - len(plan.Network) {
			plan.Configured = append(plan.Configured, relayplan.Candidate{URL: fmt.Sprintf("configured-%d", i), Source: relayplan.Configured})
		}
		a, b := pendingStartupRegistration(), pendingStartupRegistration()
		set, err := NewPlannedSender(t.Context(), plan, func(ctx context.Context, url string) (SenderEndpoint, error) {
			switch url {
			case "a":
				return rejectingRegistration{a}, nil
			case "b":
				return b, nil
			case "backup":
				return newEndpoint(), nil
			default:
				<-ctx.Done()
				return nil, ctx.Err()
			}
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer cleanupSet(t, set)
		synctest.Wait()
		a.publish(RegistrationRetrying)
		b.publish(RegistrationRetrying)
		synctest.Wait()
		if set.ReadyRelayURL() != "" || set.Status().Availability.Total != MaximumEndpoints {
			t.Fatal("displaced a live route to start the backup")
		}
		close(a.ready)
		synctest.Wait()
		if set.ReadyRelayURL() != "backup" || set.Status().Availability.Total != MaximumEndpoints {
			t.Fatalf("terminal slot was not reused: %+v", set.Registrations())
		}
	})
}
