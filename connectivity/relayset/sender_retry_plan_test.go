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

func retryRefusal(delay time.Duration) (SenderConnection, error) {
	return SenderConnection{}, &relayv2.RegistrationNotSentError{Cause: &relayv2.WebSocketDialError{
		StatusCode: http.StatusTooManyRequests, RetryAfter: delay,
	}}
}

func TestStartupRetiresReplacedRoute(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		plan := fullDiscoveryPlan(relayplan.Candidate{URL: "primary", Source: relayplan.Official})
		plan.Standby = []relayplan.Candidate{{URL: "backup", Source: relayplan.Official}}
		primary := pendingStartupRegistration()
		refused := errors.New("backup refused")
		set, err := NewPlannedSender(t.Context(), plan, func(_ context.Context, url string) (SenderEndpoint, error) {
			switch url {
			case "primary":
				return primary, nil
			case "backup":
				return nil, refused
			default:
				return nil, errors.New("configured route unavailable")
			}
		}, &SenderStartup{Admissions: NewNetworkAdmissions(plan, nil, nil)})
		if err != nil {
			t.Fatal(err)
		}
		defer cleanupSet(t, set)
		<-primary.observed
		primary.publish(RegistrationRetrying)
		if err := set.WaitReady(t.Context()); !errors.Is(err, refused) {
			t.Fatalf("unexpected startup result: %v", err)
		}
	})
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

func pendingLogin() *changingAuthorization {
	return &changingAuthorization{value: Authorization{State: AuthorizationUserActionRequired}, changed: make(chan struct{})}
}

func TestLoginAllowsEarlierVerifiedCommunityRetry(t *testing.T) {
	const (
		official  = "https://official.example"
		primary   = "https://a.example"
		standby   = "https://b.example"
		standbyID = "wss://b.example/v2/ws"
		soon      = 30 * time.Second
	)
	for _, tc := range []struct {
		name                 string
		loginAfter, extendTo time.Duration
		wantURL              string
		wantDelay            time.Duration
	}{
		{"earlier standby", 0, 0, standby, soon},
		{"login wins", 5 * time.Second, 0, official, 5 * time.Second},
		{"another share extends standby wait", 0, 2 * time.Hour, primary, time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				input := relayplan.Input{
					Now: start,
					Community: []relayplan.Candidate{
						{URL: primary, Source: relayplan.Community, Verified: true},
						{URL: standby, Source: relayplan.Community, Verified: true},
					},
					Observations: []relayplan.Observation{{Identity: standbyID, At: start, ServerRetryAt: start.Add(soon)}},
				}
				login := pendingLogin()
				auth := map[string]AuthorizationSource{official: login, "https://other.example": pendingLogin()}
				for url := range auth {
					input.Directory.Nodes = append(input.Directory.Nodes, nodedirectory.Node{Relay: url, Roles: []string{"relay"}, Status: nodedirectory.Active})
				}
				plan, err := relayplan.Build(input)
				if err != nil {
					t.Fatal(err)
				}
				var deadlines relayretry.Deadlines
				a := NewNetworkAdmissions(plan, nil, func(id string) time.Time { return deadlines.Until(id, time.Now()) })
				set := startPlannedAdmissionSender(t, t.Context(), plan, a, func(_ context.Context, url string) (SenderConnection, error) {
					if url == primary && time.Now().Equal(start) {
						return retryRefusal(time.Hour)
					}
					if url != tc.wantURL || time.Since(start) != tc.wantDelay {
						t.Errorf("unexpected dial of %s at %v", url, time.Since(start))
					}
					return blockingTestConnection(), nil
				}, auth)
				synctest.Wait()
				if st := set.Status(); st.Authorization != AuthorizationOptional || !st.StartupRetryAt.Equal(start.Add(soon)) {
					t.Fatalf("want optional login and retry in %v, got %+v", soon, st)
				}
				if tc.loginAfter > 0 {
					time.Sleep(tc.loginAfter)
					login.set(Authorization{State: AuthorizationReady})
				}
				if tc.extendTo > 0 {
					deadlines.Extend(standbyID, start, start.Add(tc.extendTo))
					time.Sleep(soon)
					synctest.Wait()
					if st := set.Status(); st.Authorization != AuthorizationOptional || !st.StartupRetryAt.Equal(start.Add(tc.wantDelay)) {
						t.Fatalf("extension lost the primary retry: %+v", st)
					}
				}
				if err := set.WaitReady(t.Context()); err != nil || set.ReadyRelayURL() != tc.wantURL || time.Since(start) != tc.wantDelay {
					t.Fatalf("ready=%s after %v, err=%v", set.ReadyRelayURL(), time.Since(start), err)
				}
			})
		})
	}
}

func TestStartupUsesScheduledRetryWhenLocalBackoffOutlastsServerLimit(t *testing.T) {
	const (
		official = "https://official.example"
		primary  = "https://a.example"
		standby  = "https://b.example"

		firstWait = time.Minute
		server    = firstWait + 2*time.Second
		earlier   = firstWait + 10*time.Second
		scheduled = firstWait + senderRelaySlowRetry
	)
	for _, tc := range []struct {
		name      string
		standbyAt time.Duration
		wake      bool
		wantPlan  time.Duration
		wantURL   string
		wantDial  time.Duration
	}{
		{"standby shortens local backoff", earlier, false, earlier, standby, earlier},
		{"later standby stays idle", scheduled + time.Second, false, scheduled, primary, scheduled},
		{"wake preserves server limit", earlier, true, earlier, primary, server},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				plan := relayplan.Plan{
					Network: []relayplan.Candidate{
						{URL: official, Source: relayplan.Official},
						{URL: primary, Source: relayplan.Community, Verified: true},
					},
					Standby: []relayplan.Candidate{{
						URL: standby, Source: relayplan.Community, Verified: true, ServerRetryAt: start.Add(tc.standbyAt),
					}},
				}
				auth := map[string]AuthorizationSource{official: pendingLogin()}
				a := NewNetworkAdmissions(plan, nil, nil)
				set := startPlannedAdmissionSender(t, t.Context(), plan, a, func(_ context.Context, url string) (SenderConnection, error) {
					elapsed := time.Since(start)
					if url == primary {
						switch elapsed {
						case 0:
							return retryRefusal(firstWait)
						case firstWait:
							return retryRefusal(server - firstWait)
						}
					}
					if url != tc.wantURL || elapsed != tc.wantDial {
						t.Errorf("unexpected dial of %s at %v", url, elapsed)
					}
					return blockingTestConnection(), nil
				}, auth)
				checkPlan := func(want time.Duration) {
					t.Helper()
					synctest.Wait()
					st := set.Status()
					if st.Authorization != AuthorizationOptional || !st.StartupRetryAt.Equal(start.Add(want)) {
						t.Fatalf("login=%v retry=%v, want optional login and retry at %v", st.Authorization, st.StartupRetryAt.Sub(start), want)
					}
				}
				checkPlan(firstWait)
				time.Sleep(firstWait)
				checkPlan(tc.wantPlan)
				if tc.wake {
					time.Sleep(time.Second)
					set.Wake()
					checkPlan(server)
				}
				if err := set.WaitReady(t.Context()); err != nil || set.ReadyRelayURL() != tc.wantURL || time.Since(start) != tc.wantDial {
					t.Fatalf("ready=%s after %v, err=%v", set.ReadyRelayURL(), time.Since(start), err)
				}
			})
		})
	}
}

func TestLoginKeepsIneligibleStandbysOutOfRegistration(t *testing.T) {
	const primary, standby = "https://a.example", "https://b.example"
	for _, tc := range []struct {
		name      string
		delay     time.Duration
		verified  bool
		officials int
	}{
		{"later deadline", 2 * time.Hour, true, 1},
		{"unverified", 30 * time.Second, false, 1},
		{"no spare slot", 30 * time.Second, true, relayplan.MaximumNetworkCandidates - 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				until := start.Add(time.Hour)
				plan := relayplan.Plan{Network: []relayplan.Candidate{
					{URL: primary, Source: relayplan.Community, Verified: true, ServerRetryAt: until},
				}}
				auth := map[string]AuthorizationSource{}
				for i := range tc.officials {
					url := fmt.Sprintf("https://official%d.example", i)
					plan.Network = append(plan.Network, relayplan.Candidate{URL: url, Source: relayplan.Official})
					auth[url] = pendingLogin()
				}
				plan.Standby = []relayplan.Candidate{{URL: standby, Identity: standby, Source: relayplan.Community, Verified: tc.verified}}
				a := NewNetworkAdmissions(plan, nil, func(id string) time.Time {
					if id == standby {
						return start.Add(tc.delay)
					}
					return time.Time{}
				})
				set := startPlannedAdmissionSender(t, t.Context(), plan, a, func(_ context.Context, url string) (SenderConnection, error) {
					t.Errorf("unexpected dial of %s", url)
					return blockingTestConnection(), nil
				}, auth)
				synctest.Wait()
				if slices.Contains(set.Registrations().Candidates, standby) {
					t.Fatal("unexpected standby promotion")
				}
				if st := set.Status(); st.Authorization != AuthorizationOptional || !st.StartupRetryAt.Equal(until) {
					t.Fatalf("lost the primary retry: %+v", st)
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
