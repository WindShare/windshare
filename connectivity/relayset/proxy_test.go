package relayset

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/connectivity/proxyroute"
	"github.com/windshare/windshare/transport/relayv2"
)

func proxyDialFailure(failure *proxyroute.Failure) error {
	return &relayv2.RegistrationNotSentError{Cause: &relayv2.WebSocketDialError{Cause: failure}}
}

func TestProxyRejectionEndsOnlyInitialRoute(t *testing.T) {
	for _, failure := range []*proxyroute.Failure{
		{Problem: proxyroute.Configuration}, {Problem: proxyroute.Certificate}, proxyroute.Rejection(http.StatusProxyAuthRequired),
	} {
		t.Run(string(failure.Problem), func(t *testing.T) {
			clock := newSenderRelayTestClock()
			clock.wait = func(context.Context, time.Duration, <-chan struct{}) error {
				return errors.New("unexpected startup retry")
			}
			dialer := &senderRelayTestDialer{dial: func(context.Context, relayv2.SenderConfig) (SenderConnection, error) {
				return SenderConnection{}, proxyDialFailure(failure)
			}}
			lifecycle := newSenderRelayTestLifecycle(t, nil, dialer, clock)
			permits := &trackingAttemptControl{}
			lifecycle.config.Attempts = permits
			if err := lifecycle.WaitReady(t.Context()); !errors.Is(err, failure) || len(clock.Waits()) != 0 {
				t.Fatalf("registration failed with %v after %v", err, clock.Waits())
			}
			if permits.released.Load() != 1 || permits.releasedFailed.Load() != 0 {
				t.Fatal("proxy rejection penalized relay admission")
			}

			cfg := receiverUnavailableConfig("https://relay.example")
			cfg.Dial = func(context.Context, relayv2.ReceiverConfig) (ReceiverConnection, error) {
				return nil, &relayv2.WebSocketDialError{Cause: failure}
			}
			wait := &receiverFakeClock{now: clock.Now()}
			owner, err := NewReceiverRecovery(ReceiverRecoveryOptions{Clock: wait})
			if err != nil {
				t.Fatal(err)
			}
			_, err = owner.Join(t.Context(), cfg)
			join, ok := errors.AsType[*ReceiverJoinFailure](err)
			if !ok || !errors.Is(err, failure) || join.RetryCause() != nil || len(wait.waits) != 0 {
				t.Fatalf("join failed with %v after %v", err, wait.waits)
			}
		})
	}
}

func TestAccountProxyRejectionStopsInitialRegistration(t *testing.T) {
	failure := proxyroute.Rejection(http.StatusProxyAuthRequired)
	config := newSenderRelayTestConfig(t, nil, nil, newSenderRelayTestClock())
	config.Candidate.Authorization = authorizationFunc(func() Authorization {
		return Authorization{State: AuthorizationTemporaryFailure, Cause: failure}
	})
	lifecycle, err := NewSenderLifecycle(config)
	if err != nil {
		t.Fatal(err)
	}
	defer lifecycle.StopRecovery()
	if err := lifecycle.WaitReady(t.Context()); !errors.Is(err, failure) {
		t.Fatalf("blocked admission: %v", err)
	}
}

func TestProxyNoticeRequiresAllRemainingRoutes(t *testing.T) {
	for _, problem := range []proxyroute.Problem{proxyroute.Connection, proxyroute.Authentication, proxyroute.Certificate} {
		sender := &Sender{everReady: true, routes: map[string]routeRegistration{"blocked": {proxyProblem: problem}}}
		for _, route := range []routeRegistration{
			{state: RegistrationPending}, {state: RegistrationAvailable}, {state: RegistrationRetrying},
			{state: RegistrationWaitingAuthorization, proxyProblem: proxyroute.Connection},
			{proxyProblem: proxyroute.Authentication}, {proxyProblem: proxyroute.Certificate}, {terminal: true},
		} {
			sender.routes["other"] = route
			var want proxyroute.Problem
			if route.terminal || route.proxyProblem == problem {
				want = problem
			}
			if got := sender.Status().Availability.ProxyProblem; got != want {
				t.Fatalf("%s with sibling %+v: got %q, want %q", problem, route, got, want)
			}
		}
	}
}

func TestSenderProxyOutageKeepsRetryAndPublicationIndependent(t *testing.T) {
	t.Run("startup", func(t *testing.T) { testSenderProxyOutage(t, nil) })
	t.Run("live", func(t *testing.T) {
		testSenderProxyOutage(t, &senderRelayTestEndpoint{accept: func(context.Context) (*relayv2.Channel, error) {
			return nil, relayv2.ErrClosed
		}})
	})
}

func testSenderProxyOutage(t *testing.T, initial SenderTransport) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		dialer := &senderRelayTestDialer{dial: func(context.Context, relayv2.SenderConfig) (SenderConnection, error) {
			if calls.Add(1) <= 3 {
				return SenderConnection{}, proxyDialFailure(&proxyroute.Failure{Problem: proxyroute.Connection})
			}
			return NewSenderConnection(&senderRelayTestEndpoint{accept: newEndpoint().Accept}), nil
		}}
		lifecycle := newSenderRelayTestLifecycle(t, initial, dialer, nil)
		sender, err := NewSender(t.Context(), []string{"relay"}, func(context.Context, string) (SenderEndpoint, error) {
			return lifecycle, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		defer sender.StopRecovery()
		synctest.Wait()
		if got := sender.Status(); calls.Load() != 1 || got.Availability.ProxyProblem != "" || got.Availability.EverReady != (initial != nil) {
			t.Fatalf("first fast retry interrupted: calls=%d status=%+v", calls.Load(), got)
		}
		var notices []proxyroute.Problem
		sender.ObserveStatus(func(s SenderStatus) {
			notices = append(notices, s.Availability.ProxyProblem)
		})
		time.Sleep(senderRelayRetryInitial)
		synctest.Wait()
		if got := sender.Status(); calls.Load() != 2 || got.Availability.ProxyProblem != proxyroute.Connection || !got.StartupRetryAt.IsZero() {
			t.Fatalf("proxy wait: calls=%d status=%+v", calls.Load(), got)
		}
		time.Sleep(2 * senderRelayRetryInitial)
		synctest.Wait()
		sender.ObserveStatus(nil)
		if calls.Load() != 3 || !slices.Equal(slices.Compact(notices), []proxyroute.Problem{"", proxyroute.Connection}) {
			t.Fatalf("unstable retry: calls=%d notices=%v", calls.Load(), notices)
		}
		sender.Wake()
		synctest.Wait()
		if got := sender.Status().Availability; calls.Load() != 4 || got.Available != 1 || got.ProxyProblem != "" {
			t.Fatalf("did not recover in place: calls=%d availability=%+v", calls.Load(), got)
		}
	})
}

func TestSenderStillPublishesWithRejectedProxy(t *testing.T) {
	for _, problem := range []proxyroute.Problem{proxyroute.Authentication, proxyroute.Certificate} {
		t.Run(string(problem), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				blocked := proxyDialFailure(&proxyroute.Failure{Problem: problem})
				rejected := make(chan struct{})
				direct := newEndpoint()
				set, err := NewSender(t.Context(), []string{"proxied", "direct"}, func(_ context.Context, url string) (SenderEndpoint, error) {
					if url == "proxied" {
						close(rejected)
						return nil, blocked
					}
					<-rejected
					return direct, nil
				})
				if err != nil {
					t.Fatal(err)
				}
				defer cleanupSet(t, set)
				if err := set.WaitReady(t.Context()); err != nil || set.ReadyRelayURL() != "direct" || set.Status().Availability.ProxyProblem != "" || time.Since(start) != 0 {
					t.Fatalf("ready=%s status=%v err=%v", set.ReadyRelayURL(), set.Status(), err)
				}
			})
		})
	}
}

func TestBlockedProxyDoesNotDelayIndependentReceiver(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const direct, proxied = "http://127.0.0.1:18090", "https://relay.example"
		cfg := liveDiscoveryConfig(t, direct, proxied)
		cfg.Receiver.Capability.Relays = []string{proxied, direct}
		dial := cfg.Dial
		rejected := make(chan struct{})
		cfg.Dial = func(ctx context.Context, req relayv2.ReceiverConfig) (ReceiverConnection, error) {
			if req.RelayBaseURL == proxied {
				close(rejected)
				return nil, &relayv2.WebSocketDialError{Cause: proxyroute.Rejection(http.StatusProxyAuthRequired)}
			}
			<-rejected
			return dial(ctx, req)
		}
		start := time.Now()
		owner, err := NewReceiverRecovery(ReceiverRecoveryOptions{})
		if err != nil {
			t.Fatal(err)
		}
		set, err := owner.Join(t.Context(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		set.Close()
		if time.Since(start) != 0 {
			t.Fatalf("healthy path waited %s", time.Since(start))
		}
		// Losing the direct route must not turn an initial proxy rejection
		// into a background credential check.
		attempts := 0
		cfg.Dial = func(ctx context.Context, req relayv2.ReceiverConfig) (ReceiverConnection, error) {
			if req.RelayBaseURL == proxied {
				t.Error("retried a rejected proxy during replacement")
				return nil, proxyroute.Rejection(http.StatusProxyAuthRequired)
			}
			attempts++
			if attempts == 1 {
				return nil, errors.New("temporary outage")
			}
			return dial(ctx, req)
		}
		replacement, err := owner.Replace(t.Context(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		replacement.Close()
	})
}

func TestSenderRecoversAfterProxyOutage(t *testing.T) {
	for _, tc := range []struct {
		failure *proxyroute.Failure
		delay   time.Duration
		wait    proxyroute.Problem
	}{
		{proxyroute.Rejection(http.StatusProxyAuthRequired), senderRelaySlowRetry, proxyroute.Authentication},
		{&proxyroute.Failure{Problem: proxyroute.Certificate}, senderRelaySlowRetry, proxyroute.Certificate},
		{&proxyroute.Failure{Problem: proxyroute.Connection}, senderRelayRetryInitial, ""},
	} {
		t.Run(string(tc.failure.Problem), func(t *testing.T) {
			initial := &senderRelayTestEndpoint{accept: func(context.Context) (*relayv2.Channel, error) { return nil, relayv2.ErrClosed }}
			accepted := new(relayv2.Channel)
			recovered := &senderRelayTestEndpoint{accept: func(context.Context) (*relayv2.Channel, error) { return accepted, nil }}
			var calls int
			dialer := &senderRelayTestDialer{dial: func(context.Context, relayv2.SenderConfig) (SenderConnection, error) {
				calls++
				if calls == 1 {
					return SenderConnection{}, proxyDialFailure(tc.failure)
				}
				return NewSenderConnection(recovered), nil
			}}
			clock := newSenderRelayTestClock()
			lifecycle := newSenderRelayTestLifecycle(t, initial, dialer, clock)
			lifecycle.config.Jitter = func(d time.Duration) time.Duration { return d }
			var states []RegistrationUpdate
			lifecycle.ObserveRegistration(func(update RegistrationUpdate) { states = append(states, update) })
			ch, err := lifecycle.Accept(t.Context())
			if err != nil || ch != accepted || calls != 2 || !slices.Equal(clock.Waits(), []time.Duration{tc.delay}) ||
				!slices.Contains(states, RegistrationUpdate{State: RegistrationPending, ProxyProblem: tc.wait}) ||
				states[len(states)-1] != (RegistrationUpdate{State: RegistrationAvailable}) {
				t.Fatalf("resume err=%v attempts=%d waits=%v states=%v", err, calls, clock.Waits(), states)
			}
		})
	}
}

func TestReceiverProxyNoticeWaitsForAllRemainingRoutes(t *testing.T) {
	var notice error
	owner, err := NewReceiverRecovery(ReceiverRecoveryOptions{
		Observe: func(o ReceiverRecoveryObservation) { notice = o.Err },
	})
	if err != nil {
		t.Fatal(err)
	}
	const a, b = "https://a.example", "https://b.example"
	owner.observe(a, 1, ReceiverRecoveryConnected, 0, nil, nil)
	owner.observe(b, 1, ReceiverRecoveryConnected, 0, nil, nil)
	auth := proxyroute.Rejection(http.StatusProxyAuthRequired)
	owner.recordFailure(a, auth)
	if cause := owner.ReconnectCause(); cause != nil {
		t.Fatalf("healthy alternative: %v", cause)
	}
	owner.recordFailure(b, &proxyroute.Failure{Problem: proxyroute.Connection})
	if cause := owner.ReconnectCause(); cause != nil {
		t.Fatalf("mixed causes: %v", cause)
	}
	owner.recordFailure(b, auth)
	if !errors.Is(owner.ReconnectCause(), auth) {
		t.Fatal("missing shared authentication problem")
	}
	cert := &proxyroute.Failure{Problem: proxyroute.Certificate}
	owner.recordFailure(b, cert)
	owner.scheduleEndpointRetry(b, receiverRetryPace{}, nil)
	if cause := owner.ReconnectCause(); cause != nil || notice != nil {
		t.Fatalf("conflicting proxy diagnoses: cause=%v notice=%v", cause, notice)
	}
	owner.recordFailure(a, cert)
	owner.scheduleEndpointRetry(a, receiverRetryPace{}, nil)
	if !errors.Is(owner.ReconnectCause(), cert) || !errors.Is(notice, cert) {
		t.Fatal("missing shared certificate problem")
	}
}

func TestReceiverReplacesSessionAfterProxyRepair(t *testing.T) {
	for _, problem := range []proxyroute.Problem{proxyroute.Authentication, proxyroute.Certificate} {
		t.Run(string(problem), func(t *testing.T) {
			testReceiverProxyRepair(t, problem)
		})
	}
}

func testReceiverProxyRepair(t *testing.T, problem proxyroute.Problem) {
	synctest.Test(t, func(t *testing.T) {
		cfg := liveDiscoveryConfig(t, "http://127.0.0.1:18090", "http://127.0.0.1:18091")
		var owner *ReceiverRecovery
		var blocked error
		owner, err := NewReceiverRecovery(ReceiverRecoveryOptions{
			Jitter: func(d time.Duration) time.Duration { return d },
			Observe: func(v ReceiverRecoveryObservation) {
				if v.Phase == ReceiverRecoveryWaiting {
					blocked = owner.ReconnectCause()
				}
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		first, err := owner.Join(t.Context(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		first.Close()
		dial := cfg.Dial
		calls := 0
		cfg.Dial = func(ctx context.Context, req relayv2.ReceiverConfig) (ReceiverConnection, error) {
			calls++
			if calls == 1 {
				return nil, &relayv2.WebSocketDialError{Cause: &proxyroute.Failure{Problem: problem}}
			}
			return dial(ctx, req)
		}
		start := time.Now()
		set, err := owner.Replace(t.Context(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer set.Close()
		if f := proxyroute.OnlyFailure(blocked); !f.RequiresAction() || f.Problem != problem || owner.ReconnectCause() != nil {
			t.Fatalf("proxy wait reason before=%v after=%v", blocked, owner.ReconnectCause())
		}
		if calls != 2 || time.Since(start) != receiverSlowRetryDelay {
			t.Fatalf("calls=%d elapsed=%v", calls, time.Since(start))
		}
	})
}

func TestProxyBlockedAliasDoesNotWaitForDirectoryCooldown(t *testing.T) {
	clock := &receiverFakeClock{now: time.Unix(1, 0)}
	owner, err := NewReceiverRecovery(ReceiverRecoveryOptions{Clock: clock})
	if err != nil {
		t.Fatal(err)
	}
	cfg := receiverUnavailableConfig()
	failure := proxyroute.Rejection(http.StatusProxyAuthRequired)
	cfg.Discovery = func() ([]string, *PendingDiscovery) {
		return nil, &PendingDiscovery{Schedule: ScheduleDiscovery(time.Minute), Cause: failure}
	}
	if _, err := owner.Join(t.Context(), cfg); !errors.Is(err, failure) || len(clock.waits) != 0 {
		t.Fatalf("error=%v waits=%v", err, clock.waits)
	}
}
