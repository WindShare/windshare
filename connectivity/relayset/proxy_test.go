package relayset

import (
	"context"
	"errors"
	"net/http"
	"slices"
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
		{Problem: proxyroute.Configuration}, proxyroute.Rejection(http.StatusProxyAuthRequired),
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

func TestProxyAuthNoticeRequiresAllRemainingRoutes(t *testing.T) {
	sender := &Sender{everReady: true, routes: map[string]routeRegistration{"blocked": {state: RegistrationProxyAuth}}}
	for _, route := range []routeRegistration{
		{state: RegistrationPending}, {state: RegistrationAvailable}, {state: RegistrationRetrying},
		{state: RegistrationProxyAuth}, {terminal: true},
	} {
		sender.routes["other"] = route
		if sender.Status().Availability.ProxyAuthRequired != (route.terminal || route.state == RegistrationProxyAuth) {
			t.Fatalf("incorrect proxy notice with sibling %+v", route)
		}
	}
}

func TestSenderStillPublishesWithRejectedProxy(t *testing.T) {
	blocked := proxyDialFailure(proxyroute.Rejection(http.StatusProxyAuthRequired))
	direct := newEndpoint()
	set, err := NewSender(t.Context(), []string{"proxied", "direct"}, func(_ context.Context, url string) (SenderEndpoint, error) {
		if url == "proxied" {
			return nil, blocked
		}
		return direct, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanupSet(t, set)
	if err := set.WaitReady(t.Context()); err != nil || set.ReadyRelayURL() != "direct" || set.Status().Availability.ProxyAuthRequired {
		t.Fatalf("ready=%s status=%v err=%v", set.ReadyRelayURL(), set.Status(), err)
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
		defer set.Close()
		if time.Since(start) != 0 {
			t.Fatalf("healthy path waited %s", time.Since(start))
		}
	})
}

func TestSenderRecoversAfterProxyOutage(t *testing.T) {
	for _, tc := range []struct {
		failure *proxyroute.Failure
		delay   time.Duration
		wait    RegistrationState
	}{
		{proxyroute.Rejection(http.StatusProxyAuthRequired), senderRelaySlowRetry, RegistrationProxyAuth},
		{&proxyroute.Failure{Problem: proxyroute.Connection}, senderRelayRetryInitial, RegistrationPending},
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
			var states []RegistrationState
			lifecycle.ObserveRegistration(func(state RegistrationState) { states = append(states, state) })
			ch, err := lifecycle.Accept(t.Context())
			if err != nil || ch != accepted || calls != 2 || !slices.Equal(clock.Waits(), []time.Duration{tc.delay}) ||
				!slices.Contains(states, tc.wait) || states[len(states)-1] != RegistrationAvailable {
				t.Fatalf("resume err=%v attempts=%d waits=%v states=%v", err, calls, clock.Waits(), states)
			}
		})
	}
}

func TestReceiverProxyNoticeWaitsForAllRemainingRoutes(t *testing.T) {
	owner, err := NewReceiverRecovery(ReceiverRecoveryOptions{})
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
}

func TestReceiverReplacesSessionAfterProxyReauthentication(t *testing.T) {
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
				return nil, &relayv2.WebSocketDialError{Cause: proxyroute.Rejection(http.StatusProxyAuthRequired)}
			}
			return dial(ctx, req)
		}
		start := time.Now()
		set, err := owner.Replace(t.Context(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer set.Close()
		if !proxyroute.OnlyFailure(blocked).RequiresAction() || owner.ReconnectCause() != nil {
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
