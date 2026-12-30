package relayset

import (
	"context"
	"errors"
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
							return retryRefusal(delay)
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

func TestStartupRetryAcrossPlanningAndSubstitution(t *testing.T) {
	const (
		primary = "https://primary.example"
		other   = "https://other.example"
		backup  = "https://backup.example"
		peer    = "https://community.example"
		soon    = 30 * time.Second
		later   = time.Hour
	)
	for _, tc := range []struct {
		name    string
		known   map[string]time.Duration
		refused map[string]time.Duration
		want    string
		delay   time.Duration
	}{
		{"healthy first wave", map[string]time.Duration{peer: soon}, nil, primary, 0},
		{"known community wait", map[string]time.Duration{peer: soon}, map[string]time.Duration{primary: later}, peer, soon},
		{"known directory wait", map[string]time.Duration{primary: later}, map[string]time.Duration{peer: soon}, peer, soon},
		{"ready official pair", map[string]time.Duration{backup: soon}, map[string]time.Duration{primary: later, other: later}, backup, soon},
		{"ready substitute", nil, map[string]time.Duration{primary: soon, other: later}, backup, 0},
		{"substitute also throttled", nil, map[string]time.Duration{primary: soon, other: later, backup: later}, primary, soon},
		{"substitute earlier", nil, map[string]time.Duration{primary: later, other: later, backup: soon}, backup, soon},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				input := relayplan.Input{Now: start}
				add := func(url, zone string, capacity uint32) {
					input.Directory.Nodes = append(input.Directory.Nodes, nodedirectory.Node{
						Relay: url, Zone: zone, CapacityMbps: capacity, Roles: []string{"relay"}, Status: nodedirectory.Active,
					})
				}
				add(primary, "global", 300)
				if tc.known[peer] != 0 || tc.refused[peer] != 0 {
					input.Community = []relayplan.Candidate{{URL: peer, Source: relayplan.Community, Verified: true}}
				} else {
					add(other, "cn", 200)
					add(backup, "global", 100)
				}
				var deadlines relayretry.Deadlines
				record := func(url string, delay time.Duration) string {
					ep, err := networkendpoint.NormalizeRelay(url)
					if err != nil {
						t.Error(err)
					}
					deadlines.Extend(ep.IdentityURL, start, start.Add(delay))
					return ep.IdentityURL
				}
				for url, delay := range tc.known {
					input.Observations = append(input.Observations, relayplan.Observation{
						Identity: record(url, delay), At: start, ServerRetryAt: start.Add(delay),
					})
				}
				plan, err := relayplan.Build(input)
				if err != nil {
					t.Fatal(err)
				}
				a := NewNetworkAdmissions(plan, nil, func(id string) time.Time { return deadlines.Until(id, time.Now()) })
				set := startPlannedAdmissionSender(t, t.Context(), plan, a, func(_ context.Context, url string) (SenderConnection, error) {
					if delay := tc.refused[url]; delay > 0 && time.Now().Equal(start) {
						record(url, delay)
						return retryRefusal(delay)
					}
					if url != tc.want || time.Since(start) != tc.delay {
						t.Errorf("unexpected dial %s after %v", url, time.Since(start))
					}
					return blockingTestConnection(), nil
				}, nil)
				synctest.Wait()
				if at := set.Status().StartupRetryAt; tc.delay > 0 && !at.Equal(start.Add(tc.delay)) {
					t.Fatalf("reported retry after %v, want %v", at.Sub(start), tc.delay)
				}
				if err := set.WaitReady(t.Context()); err != nil {
					t.Fatal(err)
				}
				frozen := set.FreezeRegistrations(nil)
				if set.ReadyRelayURL() != tc.want || time.Since(start) != tc.delay {
					t.Fatalf("ready %s after %v, want %s at %v", set.ReadyRelayURL(), time.Since(start), tc.want, tc.delay)
				}
				if tc.delay == 0 {
					if slices.Contains(frozen.Candidates, peer) || tc.want == backup && slices.Contains(frozen.Candidates, primary) {
						t.Fatalf("unused retry leaked into publication: %v", frozen.Candidates)
					}
					time.Sleep(soon)
					synctest.Wait()
				}
			})
		})
	}
}

func retryRefusal(delay time.Duration) (SenderConnection, error) {
	return SenderConnection{}, &relayv2.RegistrationNotSentError{Cause: &relayv2.WebSocketDialError{
		StatusCode: http.StatusTooManyRequests, RetryAfter: delay,
	}}
}

func TestStartupKeepsEarlierOpportunityThroughFallback(t *testing.T) {
	const (
		primary     = "https://primary.example"
		backup      = "https://backup.example"
		other       = "https://other.example"
		first       = "https://a.example"
		second      = "https://b.example"
		limitedPeer = "https://limited.example"
		soon        = 3 * time.Second
		later       = 30 * time.Second
	)
	allLimited := map[string]time.Duration{primary: later, backup: later, other: later}
	peers := []string{first, second, "https://c.example", "https://192.0.2.1", "https://198.51.100.1"}
	for _, tc := range []struct {
		name                     string
		known                    map[string]time.Duration
		peers                    []string
		transient, healthy, want string
		delay                    time.Duration
	}{
		{"first peer retries", allLimited, peers[:2], first, "", first, senderRelayRetryInitial},
		{"last peer retries", allLimited, peers[:2], second, "", second, senderRelayRetryInitial},
		{"same zone substitute throttled", nil, nil, primary, "", primary, senderRelayRetryInitial},
		{"same zone substitute ready", nil, nil, primary, backup, backup, 0},
		{"full standby", map[string]time.Duration{backup: soon}, peers, "", "", backup, soon},
		{"full standby with earlier peer", map[string]time.Duration{limitedPeer: soon}, slices.Concat(peers, []string{limitedPeer}), "", "", limitedPeer, soon},
		{"last IP standby ready", map[string]time.Duration{backup: soon}, peers, "", peers[4], peers[4], 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				input := relayplan.Input{Now: start}
				var deadlines relayretry.Deadlines
				record := func(raw string, delay time.Duration) string {
					ep, err := networkendpoint.NormalizeRelay(raw)
					if err != nil {
						t.Error(err)
					}
					deadlines.Extend(ep.IdentityURL, start, start.Add(delay))
					return ep.IdentityURL
				}
				for _, node := range []nodedirectory.Node{
					{Relay: primary, Zone: "global", CapacityMbps: 300},
					{Relay: other, Zone: "cn", CapacityMbps: 200},
					{Relay: backup, Zone: "global", CapacityMbps: 100},
				} {
					node.Status, node.Roles = nodedirectory.Active, []string{"relay"}
					input.Directory.Nodes = append(input.Directory.Nodes, node)
				}
				for url, delay := range tc.known {
					input.Observations = append(input.Observations, relayplan.Observation{
						Identity: record(url, delay), At: start, ServerRetryAt: start.Add(delay),
					})
				}
				for _, url := range tc.peers {
					input.Community = append(input.Community, relayplan.Candidate{URL: url, Source: relayplan.Community, Verified: true})
				}
				plan, err := relayplan.Build(input)
				if err != nil {
					t.Fatal(err)
				}
				a := NewNetworkAdmissions(plan, nil, func(id string) time.Time { return deadlines.Until(id, time.Now()) })
				set := startPlannedAdmissionSender(t, t.Context(), plan, a, func(_ context.Context, url string) (SenderConnection, error) {
					if time.Now().Equal(start) && url != tc.healthy {
						if url == tc.transient {
							return SenderConnection{}, &relayv2.RegistrationNotSentError{Cause: errors.New("transient transport failure")}
						}
						record(url, later)
						return retryRefusal(later)
					}
					if tc.healthy != "" && url == tc.transient {
						t.Error("displaced retry dialed after the substitute succeeded")
					}
					return blockingTestConnection(), nil
				}, nil)
				synctest.Wait()
				retry := set.Status().StartupRetryAt
				if err := set.WaitReady(t.Context()); err != nil {
					t.Fatal(err)
				}
				got := set.FreezeRegistrations(nil).Candidates
				if set.ReadyRelayURL() != tc.want || time.Since(start) != tc.delay || len(got) > relayplan.MaximumNetworkCandidates {
					t.Fatalf("ready=%s at %v, want %s at %v, candidates=%v", set.ReadyRelayURL(), time.Since(start), tc.want, tc.delay, got)
				}
				var wantRetry time.Time
				if tc.delay == soon {
					wantRetry = start.Add(soon)
				}
				if !retry.Equal(wantRetry) {
					t.Fatalf("startup deadline %v, want %v", retry, wantRetry)
				}
				if tc.healthy != "" && tc.transient != "" {
					time.Sleep(later)
					synctest.Wait()
					if slices.Contains(got, tc.transient) {
						t.Fatal("unused retry leaked into published link")
					}
				}
			})
		})
	}
}

func TestStartupLastSlotRechecksEachLocalBackoff(t *testing.T) {
	for _, extend := range []bool{false, true} {
		t.Run(fmt.Sprint("extend=", extend), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const (
					local   = "https://local.example"
					limited = "https://limited.example"
					delay   = 3 * time.Second
				)
				start := time.Now()
				plan := relayplan.Plan{
					Network: []relayplan.Candidate{{URL: local, Identity: local, Source: relayplan.Community, Verified: true}},
					Standby: []relayplan.Candidate{{URL: limited, Identity: limited, Source: relayplan.Official, ServerRetryAt: start.Add(delay)}},
				}
				for i := range MaximumEndpoints - 1 {
					url := fmt.Sprintf("https://own%d.example", i)
					plan.Configured = append(plan.Configured, relayplan.Candidate{URL: url, Identity: url, Source: relayplan.Configured, ServerRetryAt: start.Add(time.Hour)})
				}
				var deadlines relayretry.Deadlines
				a := NewNetworkAdmissions(plan, nil, func(id string) time.Time { return deadlines.Until(id, time.Now()) })
				var attempts []time.Duration
				set := startPlannedAdmissionSender(t, t.Context(), plan, a, func(_ context.Context, url string) (SenderConnection, error) {
					if url == local {
						attempts = append(attempts, time.Since(start))
						if extend && time.Since(start) >= delay {
							return blockingTestConnection(), nil
						}
						return SenderConnection{}, &relayv2.RegistrationNotSentError{Cause: errors.New("still offline")}
					}
					return blockingTestConnection(), nil
				}, nil)
				if extend {
					// By now the next local backoff crosses the deadline. Another share
					// extends it after the standby wins, before it can dial.
					time.Sleep(delay - senderRelayRetryInitial)
					synctest.Wait()
					if !set.Status().StartupRetryAt.Equal(start.Add(delay)) {
						t.Fatal("local failures held the last slot")
					}
					deadlines.Extend(limited, time.Now(), start.Add(time.Minute))
				}
				ctx, cancel := context.WithTimeout(t.Context(), 2*delay)
				defer cancel()
				if err := set.WaitReady(ctx); err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				if len(attempts) < 2 || attempts[1] != senderRelayRetryInitial {
					t.Fatalf("missed the first local retry: %v", attempts)
				}
				want, when := limited, delay
				if extend {
					want, when = local, attempts[len(attempts)-2]+senderRelayRetryMaximum
				}
				if set.ReadyRelayURL() != want || time.Since(start) != when {
					t.Fatalf("ready=%s at %v, local attempts=%v", set.ReadyRelayURL(), time.Since(start), attempts)
				}
			})
		})
	}
}

func TestSubstitutionSharesOneSlotAndRechecksServerWaits(t *testing.T) {
	const (
		first     = "https://first.example"
		alternate = "https://alternate.example"
		soon      = 2 * time.Second
		later     = time.Minute
	)
	for _, tc := range []struct {
		name                 string
		handshake, extension time.Duration
		want                 string
		delay                time.Duration
	}{
		{"original retry earlier", 0, 0, first, soon},
		{"another share extends the selected retry", 0, time.Hour, alternate, later},
		{"deadline expires during substitution", 3 * time.Second, 0, first, 3 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				candidate := func(url string) relayplan.Candidate {
					return relayplan.Candidate{URL: url, Identity: url, Source: relayplan.Official, Zone: "global"}
				}
				plan := relayplan.Plan{Network: []relayplan.Candidate{candidate(first)}, Standby: []relayplan.Candidate{candidate(alternate)}}
				for i := range MaximumEndpoints - 1 {
					url := fmt.Sprintf("https://own%d.example", i)
					plan.Configured = append(plan.Configured, relayplan.Candidate{URL: url, Identity: url, Source: relayplan.Configured, ServerRetryAt: start.Add(2 * time.Hour)})
				}
				var deadlines relayretry.Deadlines
				a := NewNetworkAdmissions(plan, nil, func(id string) time.Time { return deadlines.Until(id, time.Now()) })
				set := startPlannedAdmissionSender(t, t.Context(), plan, a, func(_ context.Context, url string) (SenderConnection, error) {
					if time.Now().Equal(start) {
						if url == first {
							deadlines.Extend(first, start, start.Add(soon))
							return retryRefusal(soon)
						}
						time.Sleep(tc.handshake)
						deadlines.Extend(alternate, time.Now(), time.Now().Add(later))
						return retryRefusal(later)
					}
					if url != tc.want || time.Since(start) != tc.delay {
						t.Errorf("unexpected registration %s at %v", url, time.Since(start))
					}
					return blockingTestConnection(), nil
				}, nil)
				synctest.Wait()
				if tc.extension != 0 {
					deadlines.Extend(first, start, start.Add(tc.extension))
				}
				if err := set.WaitReady(t.Context()); err != nil {
					t.Fatal(err)
				}
				frozen := set.FreezeRegistrations(nil)
				if len(frozen.Candidates) != MaximumEndpoints || set.ReadyRelayURL() != tc.want || time.Since(start) != tc.delay {
					t.Fatalf("ready=%s after %v, registrations=%v", set.ReadyRelayURL(), time.Since(start), frozen)
				}
				synctest.Wait()
				if len(set.endpoints) != MaximumEndpoints+1 {
					t.Fatalf("recreated a registration lifecycle: %d endpoints", len(set.endpoints))
				}
			})
		})
	}
}

func TestCommunityRetryDoesNotHideLogin(t *testing.T) {
	for _, shared := range []bool{false, true} {
		t.Run(fmt.Sprint("shared=", shared), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				until := time.Now().Add(time.Hour)
				peer := relayplan.Candidate{URL: "peer", Identity: "peer", Source: relayplan.Community, Verified: true}
				if !shared {
					peer.ServerRetryAt = until
				}
				plan := relayplan.Plan{Network: []relayplan.Candidate{{URL: "official", Source: relayplan.Official}}, Standby: []relayplan.Candidate{peer}}
				a := NewNetworkAdmissions(plan, nil, func(id string) time.Time {
					if shared && id == peer.Identity {
						return until
					}
					return time.Time{}
				})
				official := pendingStartupRegistration()
				set, err := NewPlannedSender(t.Context(), plan, func(_ context.Context, url string) (SenderEndpoint, error) {
					if url == peer.URL {
						t.Error("a sleeping community peer was started during login")
						return pendingStartupRegistration(), nil
					}
					return official, nil
				}, &SenderStartup{Admissions: a})
				if err != nil {
					t.Fatal(err)
				}
				defer cleanupSet(t, set)
				<-official.observed
				official.publish(RegistrationNeedsUserAuthorization)
				synctest.Wait()
				if status := set.Status(); status.Authorization != AuthorizationRequired || !status.StartupRetryAt.IsZero() {
					t.Fatalf("deadline hid login: %+v", status)
				}
			})
		})
	}
}

func TestAutomaticShareFallsBackAfterConfiguredRefusal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const own, peer = "https://own.example", "https://peer.example"
		start := time.Now()
		until := start.Add(30 * time.Second)
		plan, err := relayplan.Build(relayplan.Input{
			Now: start, Configured: []string{own},
			Community: []relayplan.Candidate{{URL: peer, Source: relayplan.Community, Verified: true}},
			Observations: []relayplan.Observation{{Identity: "wss://peer.example/v2/ws", At: start,
				CooldownUntil: start.Add(2 * time.Minute), ServerRetryAt: until}},
		})
		if err != nil {
			t.Fatal(err)
		}
		var deadlines relayretry.Deadlines
		a := NewNetworkAdmissions(plan, nil, func(id string) time.Time { return deadlines.Until(id, time.Now()) })
		set := startPlannedAdmissionSender(t, t.Context(), plan, a, func(_ context.Context, url string) (SenderConnection, error) {
			if url == own {
				deadlines.Extend(plan.Configured[0].Identity, start, start.Add(time.Hour))
				return retryRefusal(time.Hour)
			}
			return blockingTestConnection(), nil
		}, nil)
		synctest.Wait()
		if retry := set.Status().StartupRetryAt; !retry.Equal(until) {
			t.Fatalf("retry after %v, want %v", retry.Sub(start), until.Sub(start))
		}
		if err := set.WaitReady(t.Context()); err != nil || set.ReadyRelayURL() != peer || !time.Now().Equal(until) {
			t.Fatalf("ready=%s after %v, err=%v", set.ReadyRelayURL(), time.Since(start), err)
		}
	})
}
