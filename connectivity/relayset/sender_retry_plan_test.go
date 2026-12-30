package relayset

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/connectivity/relayplan"
	"github.com/windshare/windshare/connectivity/relayretry"
	"github.com/windshare/windshare/core/networkendpoint"
	"github.com/windshare/windshare/core/nodedirectory"
	"github.com/windshare/windshare/transport/relayv2"
)

func TestConfiguredDeadlineDoesNotConsumeNetworkAdmission(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		plan := admissionFixture()
		own := relayplan.Candidate{URL: "https://own.example", Identity: "wss://own.example/v2/ws", Source: relayplan.Configured}
		plan.Configured = []relayplan.Candidate{own}
		var deadlines relayretry.Deadlines
		now := time.Now()
		deadlines.Extend(own.Identity, now, now.Add(time.Minute))
		a := NewNetworkAdmissions(plan, nil, func(id string) time.Time { return deadlines.Until(id, time.Now()) })
		control := a.Control(own.URL)
		done := make(chan time.Time, 1)
		go func() {
			permit, err := control.Begin(t.Context(), nil)
			if permit != nil || err != nil {
				t.Errorf("configured route acquired a network slot: %v, %v", permit, err)
			}
			control.Unavailable()
			done <- time.Now()
		}()
		synctest.Wait()
		if a.inflight != 0 || a.totalActive() != 0 {
			t.Fatal("a sleeping route held capacity")
		}
		permits := beginCandidates(t, a, plan)
		defer func() {
			for _, p := range permits {
				p.Release()
			}
		}()
		until := now.Add(time.Hour)
		deadlines.Extend(own.Identity, now, until)
		if elapsed := (<-done).Sub(now); elapsed != time.Hour {
			t.Fatalf("configured dial after %v", elapsed)
		}
	})
}

func TestColdProbeRetryYieldsAndRechecksDeadline(t *testing.T) {
	for _, alternative := range []bool{false, true} {
		t.Run(fmt.Sprint("alternative=", alternative), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				node := relayplan.Candidate{URL: "https://a.example", Identity: "wss://a.example/v2/ws", Source: relayplan.Community}
				backup := relayplan.Candidate{URL: "https://b.example", Identity: "wss://b.example/v2/ws", Source: relayplan.Community, Verified: true}
				plan := relayplan.Plan{Network: []relayplan.Candidate{node}}
				if alternative {
					plan.Standby = []relayplan.Candidate{backup}
				}
				var deadlines relayretry.Deadlines
				a := NewNetworkAdmissions(plan, nil, func(id string) time.Time { return deadlines.Until(id, time.Now()) })
				until := start.Add(time.Hour)
				set, err := NewPlannedSender(t.Context(), plan, func(_ context.Context, url string) (SenderEndpoint, error) {
					if url == node.URL && time.Now().Before(until) {
						deadlines.Extend(node.Identity, start, until)
						return nil, &relayretry.Deferred{Until: until}
					}
					return newEndpoint(), nil
				}, &SenderStartup{Admissions: a})
				if err != nil {
					t.Fatal(err)
				}
				defer set.StopRecovery()
				synctest.Wait()
				if !alternative && !set.Status().StartupRetryAt.Equal(until) {
					t.Fatal("missing retry time for sole cold route")
				}
				if err := set.WaitReady(t.Context()); err != nil {
					t.Fatal(err)
				}
				want, when := node.URL, until
				if alternative {
					want, when = backup.URL, start
				}
				if set.ReadyRelayURL() != want || !time.Now().Equal(when) || !set.Status().StartupRetryAt.IsZero() {
					t.Fatalf("unexpected publication %s after %v", set.ReadyRelayURL(), time.Since(start))
				}
			})
		})
	}
}

func TestPlannedSenderRetriesIndependentlyAcrossSources(t *testing.T) {
	const (
		peer     = "https://peer.example"
		official = "https://official0.example"
		soon     = 30 * time.Second
	)
	for _, tc := range []struct {
		name                                 string
		officials                            int
		directoryDelay, peerDelay, extension time.Duration
		wantURL                              string
		wantDelay                            time.Duration
	}{
		{"community first", 1, time.Hour, soon, 0, peer, soon},
		{"full directory wave", relayplan.MaximumNetworkCandidates, time.Hour, soon, 0, peer, soon},
		{"official first", 1, soon, time.Hour, 0, official, soon},
		{"community only locally cooled", 1, time.Hour, 0, 0, peer, 0},
		{"another share extends community deadline", 1, time.Minute, soon, time.Hour, official, time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				input := relayplan.Input{Now: start, Community: []relayplan.Candidate{{URL: peer, Source: relayplan.Community, Verified: true}}}
				observe := func(url string, delay time.Duration) string {
					ep, err := networkendpoint.NormalizeRelay(url)
					if err != nil {
						t.Fatal(err)
					}
					fact := relayplan.Observation{Identity: ep.IdentityURL, At: start, CooldownUntil: start.Add(2 * time.Minute)}
					if delay > 0 {
						fact.ServerRetryAt = start.Add(delay)
					}
					input.Observations = append(input.Observations, fact)
					return ep.IdentityURL
				}
				peerID := observe(peer, tc.peerDelay)
				for i := range tc.officials {
					url := fmt.Sprintf("https://official%d.example", i)
					input.Directory.Nodes = append(input.Directory.Nodes, nodedirectory.Node{Relay: url, Roles: []string{"relay"}, Status: nodedirectory.Active})
					observe(url, tc.directoryDelay)
				}
				plan, err := relayplan.Build(input)
				if err != nil {
					t.Fatal(err)
				}
				admissions := NewNetworkAdmissions(plan, nil, func(identity string) time.Time {
					// A sibling share extends the deadline while this registration sleeps.
					if identity == peerID && tc.extension > 0 && time.Now().After(start) {
						return start.Add(tc.extension)
					}
					return time.Time{}
				})
				set := startPlannedAdmissionSender(t, t.Context(), plan, admissions, func(_ context.Context, url string) (SenderConnection, error) {
					if elapsed := time.Since(start); elapsed < tc.wantDelay || url != tc.wantURL {
						t.Errorf("unexpected dial of %s at %v", url, elapsed)
					}
					return blockingTestConnection(), nil
				}, nil)
				if err := set.WaitReady(t.Context()); err != nil {
					t.Fatal(err)
				}
				if got, delay := set.ReadyRelayURL(), time.Since(start); got != tc.wantURL || delay != tc.wantDelay {
					t.Fatalf("first ready %s at %v, want %s at %v", got, delay, tc.wantURL, tc.wantDelay)
				}
			})
		})
	}
}

func TestStartupRetainsEarliestRetryAcrossSources(t *testing.T) {
	const (
		soon  = 30 * time.Second
		later = 5 * time.Minute
		full  = relayplan.MaximumNetworkCandidates
	)
	for _, tc := range []struct {
		name          string
		officials     int
		officialDelay time.Duration
		peerDelays    []time.Duration
		wantDelay     time.Duration
		wantPeers     []int
	}{
		{"full directory", full, time.Hour, []time.Duration{soon}, soon, []int{0}},
		{"earliest peer ranked last", full - 1, time.Hour, []time.Duration{later, soon}, soon, []int{0, 1}},
		{"earlier officials", full, soon, []time.Duration{later}, soon, nil},
		{"equal deadlines keep directory priority", full, soon, []time.Duration{soon}, soon, nil},
		{"deadlines straddle directory", full, later, []time.Duration{time.Hour, soon}, soon, []int{1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				input := relayplan.Input{Now: start}
				for i := range tc.officials {
					url := fmt.Sprintf("https://official%d.example", i)
					ep, err := networkendpoint.NormalizeRelay(url)
					if err != nil {
						t.Fatal(err)
					}
					input.Directory.Nodes = append(input.Directory.Nodes, nodedirectory.Node{Relay: url, Roles: []string{"relay"}, Status: nodedirectory.Active})
					input.Observations = append(input.Observations, relayplan.Observation{Identity: ep.IdentityURL, At: start, ServerRetryAt: start.Add(tc.officialDelay)})
				}
				for i := range tc.peerDelays {
					input.Community = append(input.Community, relayplan.Candidate{URL: fmt.Sprintf("https://peer%d.example", i), Source: relayplan.Community, Verified: true})
				}
				plan, err := relayplan.Build(input)
				if err != nil {
					t.Fatal(err)
				}
				var deadlines relayretry.Deadlines
				admissions := NewNetworkAdmissions(plan, nil, func(id string) time.Time { return deadlines.Until(id, time.Now()) })
				set := startPlannedAdmissionSender(t, t.Context(), plan, admissions, func(_ context.Context, url string) (SenderConnection, error) {
					for i, peer := range plan.Network {
						if url == peer.URL && time.Now().Equal(start) {
							delay := tc.peerDelays[i]
							deadlines.Extend(peer.Identity, start, start.Add(delay))
							return SenderConnection{}, &relayv2.RegistrationNotSentError{Cause: &relayv2.WebSocketDialError{StatusCode: http.StatusTooManyRequests, RetryAfter: delay}}
						}
					}
					if time.Since(start) != tc.wantDelay {
						t.Errorf("unexpected dial of %s at %v", url, time.Since(start))
					}
					return blockingTestConnection(), nil
				}, nil)
				synctest.Wait()
				retry := set.Status().StartupRetryAt
				if err := set.WaitReady(t.Context()); err != nil {
					t.Fatal(err)
				}
				got := set.FreezeRegistrations(nil).Candidates
				if retry.Sub(start) != tc.wantDelay || time.Since(start) != tc.wantDelay || len(got) != full {
					t.Fatalf("retry=%v ready=%v candidates=%v, want %v with %d candidates", retry.Sub(start), time.Since(start), got, tc.wantDelay, full)
				}
				for i, peer := range plan.Network {
					if slices.Contains(got, peer.URL) != slices.Contains(tc.wantPeers, i) {
						t.Fatalf("retained %v, want community indices %v", got, tc.wantPeers)
					}
				}
			})
		})
	}
}

func TestStartupRechecksStandbyForLastNetworkSlot(t *testing.T) {
	const (
		active  = "https://active.example"
		standby = "https://standby.example"
		first   = 30 * time.Second
	)
	for _, tc := range []struct {
		name   string
		source relayplan.Source
		state  RegistrationState
	}{
		{"another refusal extends the peer deadline", relayplan.Community, RegistrationRetryAfter},
		{"same-zone alternate throttled after planning", relayplan.Official, RegistrationRetryAfter},
		{"source reservation has no wake time", relayplan.Community, RegistrationWaitingSource},
		{"transport retry has no server deadline", relayplan.Community, RegistrationRetrying},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				plan := relayplan.Plan{
					Network: []relayplan.Candidate{{URL: active, Identity: active, Source: tc.source, Zone: "global"}},
					Standby: []relayplan.Candidate{{URL: standby, Identity: standby, Source: relayplan.Official, Zone: "global"}},
				}
				for i := range MaximumEndpoints - 1 {
					plan.Configured = append(plan.Configured, relayplan.Candidate{URL: fmt.Sprintf("configured%d", i), Source: relayplan.Configured})
				}
				var deadlines relayretry.Deadlines
				a := NewNetworkAdmissions(plan, nil, func(id string) time.Time { return deadlines.Until(id, time.Now()) })
				route := pendingStartupRegistration()
				set, err := NewPlannedSender(t.Context(), plan, func(_ context.Context, url string) (SenderEndpoint, error) {
					if url == active {
						return route, nil
					}
					return pendingStartupRegistration(), nil
				}, &SenderStartup{Admissions: a})
				if err != nil {
					t.Fatal(err)
				}
				defer cleanupSet(t, set)
				<-route.observed
				deadlines.Extend(standby, start, start.Add(time.Minute))
				if tc.state == RegistrationRetryAfter {
					deadlines.Extend(active, start, start.Add(first))
					route.publish(RegistrationRetryAfter)
					if !slices.Contains(set.Registrations().Candidates, active) {
						t.Fatal("lost the earlier retry")
					}
					time.Sleep(first)
					route.publish(RegistrationPending)
					deadlines.Extend(active, time.Now(), start.Add(time.Hour))
				}
				route.publish(tc.state)
				got := set.Registrations().Candidates
				if !slices.Contains(got, standby) || slices.Contains(got, active) || len(got) != MaximumEndpoints {
					t.Fatalf("standby did not take the last network slot: %v", got)
				}
			})
		})
	}
}
