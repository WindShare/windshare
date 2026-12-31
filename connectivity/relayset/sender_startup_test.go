package relayset

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/connectivity/relayplan"
	"github.com/windshare/windshare/connectivity/relayretry"
	"github.com/windshare/windshare/core/nodedirectory"
	"github.com/windshare/windshare/transport/relayv2"
)

func TestVerifiedReserveCannotInterruptLocalRetry(t *testing.T) {
	const (
		ip           = "https://1.1.1.1"
		otherIP      = "https://8.8.8.8"
		firstFailure = 10 * time.Millisecond
		spareAt      = 200 * time.Millisecond
		readyAt      = 300 * time.Millisecond
	)
	for _, reserve := range []bool{false, true} {
		t.Run(fmt.Sprintf("reserve=%t", reserve), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				input := relayplan.Input{Now: start}
				urls := []string{"https://a.example", "https://b.example", ip, otherIP}
				if reserve {
					urls = append(urls, "https://c.example", "https://d.example")
				}
				for _, url := range urls {
					input.Community = append(input.Community, relayplan.Candidate{URL: url, Source: relayplan.Community, Verified: true})
				}
				plan, err := relayplan.Build(input)
				if err != nil {
					t.Fatal(err)
				}
				var calls, spares atomic.Int32
				a := NewNetworkAdmissions(plan, nil, nil)
				set := startPlannedAdmissionSender(t, t.Context(), plan, a, func(ctx context.Context, url string) (SenderConnection, error) {
					switch url {
					case urls[0], urls[1]:
						if time.Now().Equal(start) {
							return transientStartupFailure()
						}
						<-ctx.Done()
					case ip:
						if calls.Add(1) == 1 {
							time.Sleep(firstFailure)
							return transientStartupFailure()
						}
						if elapsed := time.Since(start); elapsed != firstFailure+senderRelayRetryInitial {
							t.Errorf("IP retry started at %v", elapsed)
						}
						if err := waitDialDelay(ctx, readyAt-time.Since(start)); err != nil {
							t.Errorf("IP retry interrupted at %v: %v", time.Since(start), err)
							return SenderConnection{}, err
						}
						return blockingTestConnection(), nil
					case otherIP:
						time.Sleep(spareAt)
					default:
						spares.Add(1)
						if time.Since(start) != spareAt {
							t.Errorf("spare started at %v", time.Since(start))
						}
						<-ctx.Done()
					}
					return SenderConnection{}, &relayv2.RegistrationNotSentError{Cause: relayv2.ErrProtocol}
				}, nil)
				time.Sleep(readyAt)
				synctest.Wait()
				var wantSpares int32
				if reserve {
					wantSpares = 1
				}
				if set.ReadyRelayURL() != ip || calls.Load() != 2 || spares.Load() != wantSpares {
					t.Fatalf("winner=%q IP calls=%d spare dials=%d", set.ReadyRelayURL(), calls.Load(), spares.Load())
				}
			})
		})
	}
}

func transientStartupFailure() (SenderConnection, error) {
	return SenderConnection{}, &relayv2.RegistrationNotSentError{Cause: errors.New("temporary transport failure")}
}

const (
	peerA = "https://a.example"
	peerB = "https://b.example"
)

func startupPlan(t *testing.T, officials int) relayplan.Plan {
	t.Helper()
	input := relayplan.Input{Now: time.Now()}
	for i := range officials {
		input.Directory.Nodes = append(input.Directory.Nodes, nodedirectory.Node{
			Relay: fmt.Sprintf("https://official%d.example", i), Zone: fmt.Sprintf("zone%d", i),
			Status: nodedirectory.Active, Roles: []string{"relay"}, CapacityMbps: 100,
		})
	}
	for _, url := range []string{peerA, peerB} {
		input.Community = append(input.Community, relayplan.Candidate{URL: url, Source: relayplan.Community, Verified: true})
	}
	plan, err := relayplan.Build(input)
	if err != nil {
		t.Fatal(err)
	}
	return plan
}

func startupAdmissions(plan relayplan.Plan) (*NetworkAdmissions, func(string, time.Duration) (SenderConnection, error)) {
	var deadlines relayretry.Deadlines
	a := NewNetworkAdmissions(plan, nil, func(id string) time.Time { return deadlines.Until(id, time.Now()) })
	return a, func(url string, delay time.Duration) (SenderConnection, error) {
		candidate, _ := a.route(url)
		deadlines.Extend(candidate.Identity, time.Now(), time.Now().Add(delay))
		return retryRefusal(delay)
	}
}

func TestLoginKeepsEarliestCommunityRetry(t *testing.T) {
	for _, tc := range []struct {
		name string
		a, b time.Duration
		want string
		at   time.Duration
		full bool
	}{
		{"later standby", time.Second, time.Hour, peerA, time.Second, false},
		{"terminal standby", time.Second, 0, peerA, time.Second, false},
		{"earlier standby", time.Hour, time.Second, peerB, time.Second, false},
		{"local retry", 0, time.Hour, peerA, senderRelayRetryInitial, false},
		{"last slot later standby", time.Second, time.Hour, peerA, time.Second, true},
		{"last slot terminal standby", time.Second, 0, peerA, time.Second, true},
		{"last slot earlier standby", time.Hour, time.Second, peerB, time.Second, true},
		{"last slot local retry", 0, time.Hour, peerA, senderRelayRetryInitial, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				plan := startupPlan(t, 2)
				if tc.full {
					for i := range MaximumEndpoints - len(plan.Network) {
						url := fmt.Sprintf("https://own%d.example", i)
						plan.Configured = append(plan.Configured, relayplan.Candidate{URL: url, Identity: url, Source: relayplan.Configured})
					}
				}
				a, refuse := startupAdmissions(plan)
				changed := make(chan struct{})
				auth := map[string]AuthorizationSource{}
				for _, c := range plan.Network {
					if c.Source == relayplan.Official {
						auth[c.URL] = authorizationFunc(func() Authorization {
							return Authorization{State: AuthorizationUserActionRequired, Changed: changed}
						})
					}
				}
				var attempts atomic.Int32
				set := startPlannedAdmissionSender(t, t.Context(), plan, a, func(_ context.Context, url string) (SenderConnection, error) {
					if c, _ := a.route(url); c.Source == relayplan.Configured {
						return SenderConnection{}, &relayv2.RegistrationNotSentError{Cause: relayv2.ErrProtocol}
					}
					attempts.Add(1)
					if time.Now().After(start) {
						return blockingTestConnection(), nil
					}
					switch url {
					case peerA:
						if tc.a == 0 {
							return transientStartupFailure()
						}
						return refuse(url, tc.a)
					case peerB:
						if tc.b > 0 {
							return refuse(url, tc.b)
						}
					default:
						t.Errorf("unexpected dial %s", url)
					}
					return SenderConnection{}, &relayv2.RegistrationNotSentError{Cause: relayv2.ErrProtocol}
				}, auth)
				set.ObserveStatus(func(status SenderStatus) {
					if status.Authorization == AuthorizationRequired {
						t.Error("CLI would stop a recoverable share")
					}
				})
				synctest.Wait()
				var wantDeadline time.Time
				if tc.a > 0 {
					wantDeadline = start.Add(tc.at)
				}
				if st := set.Status(); st.Authorization != AuthorizationOptional || !st.StartupRetryAt.Equal(wantDeadline) {
					t.Fatalf("want optional login and retry %v, got %+v", wantDeadline, st)
				}
				time.Sleep(tc.at)
				synctest.Wait()
				if set.ReadyRelayURL() != tc.want || attempts.Load() != 3 {
					t.Fatalf("winner=%q attempts=%d", set.ReadyRelayURL(), attempts.Load())
				}
			})
		})
	}
}

func TestEarlierPlannedDeadlineDuringLogin(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		plan := startupPlan(t, 1)
		until := start.Add(time.Second)
		plan.Standby[0].ServerRetryAt = until
		a, refuse := startupAdmissions(plan)
		changed := make(chan struct{})
		auth := map[string]AuthorizationSource{
			plan.Network[0].URL: authorizationFunc(func() Authorization {
				return Authorization{State: AuthorizationUserActionRequired, Changed: changed}
			}),
		}
		var calls atomic.Int32
		set := startPlannedAdmissionSender(t, t.Context(), plan, a, func(_ context.Context, url string) (SenderConnection, error) {
			calls.Add(1)
			if url == peerA {
				return refuse(url, time.Hour)
			}
			return blockingTestConnection(), nil
		}, auth)
		synctest.Wait()
		if st := set.Status(); st.Authorization != AuthorizationOptional || !st.StartupRetryAt.Equal(until) || calls.Load() != 1 {
			t.Fatalf("status=%+v dials=%d", st, calls.Load())
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if set.ReadyRelayURL() != peerB || calls.Load() != 2 {
			t.Fatalf("winner=%q dials=%d", set.ReadyRelayURL(), calls.Load())
		}
	})
}

func TestSourceReleaseReentersFullStartup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		plan := startupPlan(t, 3)
		a, refuse := startupAdmissions(plan)
		changed := make(chan struct{})
		var attempts, preparations atomic.Int32
		set, err := NewPlannedSender(t.Context(), plan, func(_ context.Context, url string) (SenderEndpoint, error) {
			cfg := newSenderRelayTestConfig(t, nil, &senderRelayTestDialer{dial: func(context.Context, relayv2.SenderConfig) (SenderConnection, error) {
				attempts.Add(1)
				if url == peerA {
					return blockingTestConnection(), nil
				}
				return refuse(url, time.Hour)
			}}, nil)
			cfg.Candidate = Candidate{PublicURL: url}
			cfg.Attempts = a.Control(url)
			if url == peerA {
				preparations.Add(1)
				cfg.ReserveSource = func() SourceReservation {
					select {
					case <-changed:
						return SourceReservation{Release: func() {}}
					default:
						return SourceReservation{Changed: changed}
					}
				}
			}
			return NewSenderLifecycle(cfg)
		}, &SenderStartup{Admissions: a})
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			set.StopRecovery()
			set.workers.Wait()
		}()
		synctest.Wait()
		if got := set.Registrations().Candidates; len(got) != relayplan.MaximumNetworkCandidates || slices.Contains(got, peerA) || attempts.Load() != 4 {
			t.Fatalf("quota wait blocked fallback: %v dials=%d", got, attempts.Load())
		}
		time.Sleep(100 * time.Millisecond)
		close(changed)
		synctest.Wait()
		if set.ReadyRelayURL() != peerA || attempts.Load() != 5 || preparations.Load() != 1 {
			t.Fatalf("winner=%q dials=%d preparations=%d", set.ReadyRelayURL(), attempts.Load(), preparations.Load())
		}
		frozen := set.FreezeRegistrations(nil)
		if !slices.Contains(frozen.Candidates, peerA) || len(frozen.Candidates) != relayplan.MaximumNetworkCandidates {
			t.Fatal(frozen)
		}
	})
}

func TestLastCommunityRouteWaitsOnlyForBoundedWork(t *testing.T) {
	for _, wait := range []string{"quota", "shared check", "check backoff"} {
		t.Run(wait, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				checked := make(chan struct{})
				const delay = time.Second
				start := time.Now()
				var reservations, dials, released atomic.Int32
				set, err := NewSender(t.Context(), []string{peerA}, func(context.Context, string) (SenderEndpoint, error) {
					cfg := newSenderRelayTestConfig(t, nil, &senderRelayTestDialer{dial: func(context.Context, relayv2.SenderConfig) (SenderConnection, error) {
						dials.Add(1)
						return blockingTestConnection(), nil
					}}, nil)
					cfg.ReserveSource = func() SourceReservation {
						if reservations.Add(1) > 1 {
							return SourceReservation{Release: func() { released.Add(1) }}
						}
						switch wait {
						case "shared check":
							return SourceReservation{CheckDone: checked}
						case "check backoff":
							return SourceReservation{Failure: errors.New("check unavailable"), RetryAfter: delay}
						default:
							return SourceReservation{Changed: checked}
						}
					}
					return NewSenderLifecycle(cfg)
				})
				if err != nil {
					t.Fatal(err)
				}
				defer func() { set.StopRecovery(); set.workers.Wait() }()
				synctest.Wait()
				if dials.Load() != 0 || reservations.Load() != 1 {
					t.Fatal("source wait spent a handshake or polled")
				}
				if wait == "quota" {
					ctx, cancel := context.WithTimeout(t.Context(), delay)
					defer cancel()
					if err := set.WaitReady(ctx); !errors.Is(err, errSourceCapacity) || !time.Now().Equal(start) {
						t.Fatalf("quota-only startup took %v: %v", time.Since(start), err)
					}
					return
				}
				time.Sleep(delay)
				close(checked)
				synctest.Wait()
				if set.ReadyRelayURL() != peerA || dials.Load() != 1 || reservations.Load() != 2 || released.Load() != 0 {
					t.Fatalf("winner=%q dials=%d reservations=%d released=%d", set.ReadyRelayURL(), dials.Load(), reservations.Load(), released.Load())
				}
			})
		})
	}
}

func TestStandbyCannotTakePermitBetweenDeadlineAndCallback(t *testing.T) {
	plan := startupPlan(t, 2)
	a := NewNetworkAdmissions(plan, nil, nil)
	first, second := plan.Network[0].URL, plan.Network[1].URL
	permit, err := a.Control(second).Begin(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer permit.Release()
	if a.suspend([]string{first, second}) {
		t.Fatal("suspended an in-flight handshake")
	}
	if a.states[0].standby || a.states[1].standby {
		t.Fatal("failed substitution partially changed eligibility")
	}
	if !permit.Admit() {
		t.Fatal("live permit could not finish")
	}
}
