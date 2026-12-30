package relayset

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/windshare/windshare/connectivity/relayplan"
	"github.com/windshare/windshare/core/serviceauthority"
	v2 "github.com/windshare/windshare/relay/protocol/v2"
	"github.com/windshare/windshare/transport/relayv2"
)

func TestRegistrationDeliveryPreservesRecoveryMode(t *testing.T) {
	notSent := fmt.Errorf("dial wrapper: %w", &relayv2.RegistrationNotSentError{Cause: errors.New("upgrade refused")})
	missingRoute := &relayv2.RegistrationNotSentError{Cause: &relayv2.WebSocketRouteError{}}
	uncertain := errors.New("register acknowledgement lost")
	absent := &relayv2.RelayError{Code: v2.ErrorNotFound}
	admission := &relayv2.RelayError{Code: v2.ErrorAdmission, RetryAfter: 250 * time.Millisecond}
	for _, test := range []struct {
		name     string
		failures []error
		modes    []v2.RegistrationMode
	}{
		{"route missing after uncertain delivery", []error{uncertain, missingRoute}, []v2.RegistrationMode{v2.RegistrationFresh, v2.RegistrationResume, v2.RegistrationResume}},
		{"initial outage", []error{notSent}, []v2.RegistrationMode{v2.RegistrationFresh, v2.RegistrationFresh}},
		{"fresh capacity refusal stays fresh", []error{admission}, []v2.RegistrationMode{v2.RegistrationFresh, v2.RegistrationFresh}},
		{"resume capacity refusal stays resume", []error{uncertain, admission}, []v2.RegistrationMode{v2.RegistrationFresh, v2.RegistrationResume, v2.RegistrationResume}},
		{"uncertain registration then outage", []error{uncertain, notSent}, []v2.RegistrationMode{v2.RegistrationFresh, v2.RegistrationResume, v2.RegistrationResume}},
		{"absent registration then outage", []error{uncertain, absent, notSent}, []v2.RegistrationMode{v2.RegistrationFresh, v2.RegistrationResume, v2.RegistrationFresh, v2.RegistrationFresh}},
	} {
		t.Run(test.name, func(t *testing.T) {
			attempts := 0
			dialer := &senderRelayTestDialer{dial: func(context.Context, relayv2.SenderConfig) (SenderConnection, error) {
				attempts++
				if attempts <= len(test.failures) {
					return SenderConnection{}, test.failures[attempts-1]
				}
				return NewSenderConnection(&senderRelayTestEndpoint{}), nil
			}}
			lifecycle := newSenderRelayTestLifecycle(t, nil, dialer, newSenderRelayTestClock())
			t.Cleanup(lifecycle.StopRecovery)
			if err := lifecycle.WaitReady(t.Context()); err != nil {
				t.Fatal(err)
			}
			configs, _ := dialer.Snapshot()
			if len(configs) != len(test.modes) {
				t.Fatalf("dials = %d, want %d", len(configs), len(test.modes))
			}
			for index, config := range configs {
				if config.Init.Mode != test.modes[index] {
					t.Fatalf("attempt %d mode = %v, want %v", index, config.Init.Mode, test.modes[index])
				}
			}
		})
	}
}

func TestInitialMissingWebSocketRouteRetiresOnlyThisLifecycle(t *testing.T) {
	failure := &relayv2.RegistrationNotSentError{Cause: &relayv2.WebSocketRouteError{}}
	dialer := &senderRelayTestDialer{dial: func(context.Context, relayv2.SenderConfig) (SenderConnection, error) {
		return SenderConnection{}, failure
	}}
	clock := newSenderRelayTestClock()
	clock.wait = func(context.Context, time.Duration, <-chan struct{}) error {
		return errors.New("missing initial route retried")
	}
	lifecycle := newSenderRelayTestLifecycle(t, nil, dialer, clock)
	t.Cleanup(lifecycle.StopRecovery)
	if err := lifecycle.WaitReady(t.Context()); !errors.Is(err, failure) {
		t.Fatal(err)
	}
}

func TestAttributionAndCleanupUseDeliveryResultIndependentlyOfObservations(t *testing.T) {
	for _, notSent := range []bool{true, false} {
		t.Run(fmt.Sprintf("notSent=%t", notSent), func(t *testing.T) {
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			dialer := &senderRelayTestDialer{dial: func(_ context.Context, config relayv2.SenderConfig) (SenderConnection, error) {
				// Cancellation can replace the returned error, but the raw delivery
				// result still owns attribution and cleanup.
				stop()
				failure := errors.New("connection lost")
				if notSent {
					// Optional diagnostic events are deliberately absent.
					return SenderConnection{}, &relayv2.RegistrationNotSentError{Cause: failure}
				}
				// A wrapper may report a failed internal dial before another attempt
				// leaves registration delivery uncertain. Its final result owns policy.
				config.Dial.ObserveStage(relayv2.DialStage{Stage: relayv2.DialStageWebSocket, Failure: failure})
				return SenderConnection{}, failure
			}}
			var deliveries []serviceauthority.RegistrationDelivery
			config := newSenderRelayTestConfig(t, nil, dialer, nil)
			config.Candidate.Authorization = authorizationFunc(func() Authorization {
				return Authorization{State: AuthorizationReady, Reservation: func(delivery serviceauthority.RegistrationDelivery) serviceauthority.ShareAttribution {
					deliveries = append(deliveries, delivery)
					if delivery == serviceauthority.RegistrationNotSent {
						return serviceauthority.ShareAttributionPending
					}
					return serviceauthority.ShareAttributionAccount
				}}
			})
			lifecycle, err := NewSenderLifecycle(config)
			if err != nil {
				t.Fatal(err)
			}
			defer lifecycle.StopRecovery()
			if err := lifecycle.WaitReady(ctx); !errors.Is(err, context.Canceled) {
				t.Fatalf("startup wait = %v", err)
			}
			if len(deliveries) != 1 || (deliveries[0] == serviceauthority.RegistrationNotSent) != notSent {
				t.Fatalf("registration delivery = %v, want unsent=%t", deliveries, notSent)
			}
			err = lifecycle.Cleanup(ctx)
			if notSent && err != nil || !notSent && !errors.Is(err, context.Canceled) {
				t.Fatalf("cleanup = %v, notSent=%t", err, notSent)
			}
		})
	}
}

func TestFreshAccessDeniedReleasesReservationAndSkipsCleanupStop(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	var order []string
	var deliveries []serviceauthority.RegistrationDelivery
	var src *trackingAnonymousSource
	src = &trackingAnonymousSource{
		reserve: func() Authorization {
			return Authorization{
				State:     AuthorizationReady,
				Anonymous: true,
				Reservation: func(delivery serviceauthority.RegistrationDelivery) serviceauthority.ShareAttribution {
					deliveries = append(deliveries, delivery)
					if src.invalidated.Load() == 0 {
						order = append(order, "finish_before_invalidate")
					} else {
						order = append(order, "finish_after_invalidate")
					}
					return serviceauthority.ShareAttributionAnonymous
				},
			}
		},
	}
	dialer := &senderRelayTestDialer{dial: func(context.Context, relayv2.SenderConfig) (SenderConnection, error) {
		return SenderConnection{}, &relayv2.RelayError{Code: v2.ErrorAccessDenied}
	}}
	cfg := newSenderRelayTestConfig(t, nil, dialer, nil)
	cfg.Candidate.Authorization = src
	lifecycle, err := NewSenderLifecycle(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer lifecycle.StopRecovery()
	err = lifecycle.WaitReady(ctx)
	if authErr, ok := errors.AsType[*AuthorizationError](err); !ok || authErr.State != AuthorizationAnonymousDisallowed {
		t.Fatalf("WaitReady() = %v, want AuthorizationAnonymousDisallowed", err)
	}
	if src.invalidated.Load() != 1 {
		t.Fatalf("InvalidateAnonymous calls = %d, want 1", src.invalidated.Load())
	}
	if len(deliveries) != 1 || deliveries[0] != serviceauthority.RegistrationNotSent {
		t.Fatalf("deliveries = %v, want [RegistrationNotSent]", deliveries)
	}
	if !slices.Equal(order, []string{"finish_after_invalidate"}) {
		t.Fatalf("invalidation/reservation order = %v, want [finish_after_invalidate]", order)
	}
	// Cleanup with an already-canceled context succeeds only when mayHaveRegistered
	// stayed false and no superfluous STOP dial is attempted.
	canceledCtx, cancelCleanup := context.WithCancel(t.Context())
	cancelCleanup()
	if err := lifecycle.Cleanup(canceledCtx); err != nil {
		t.Fatalf("Cleanup() = %v, want nil (no STOP dial for refused fresh REGISTER)", err)
	}
}

func TestStartupResumeAfterAnonymousRegisterPreservesAnonymousAccessDenied(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	attempts := 0
	src := &trackingAnonymousSource{
		reserve: func() Authorization {
			return Authorization{State: AuthorizationReady, Anonymous: true}
		},
	}
	dialer := &senderRelayTestDialer{dial: func(_ context.Context, cfg relayv2.SenderConfig) (SenderConnection, error) {
		attempts++
		if attempts == 1 {
			if cfg.Init.Mode != v2.RegistrationFresh {
				t.Errorf("attempt 1 mode = %v, want RegistrationFresh", cfg.Init.Mode)
			}
			return SenderConnection{}, errors.New("lost register ack")
		}
		if cfg.Init.Mode != v2.RegistrationResume {
			t.Errorf("attempt 2 mode = %v, want RegistrationResume", cfg.Init.Mode)
		}
		return SenderConnection{}, &relayv2.RelayError{Code: v2.ErrorAccessDenied}
	}}
	clock := newSenderRelayTestClock()
	clock.wait = func(context.Context, time.Duration, <-chan struct{}) error { return nil }
	cfg := newSenderRelayTestConfig(t, nil, dialer, clock)
	cfg.Candidate.Authorization = src
	var excluded Attempt
	cfg.ObserveAttempt = func(attempt Attempt) {
		if attempt.State == AttemptAuthorization && attempt.Terminal {
			excluded = attempt
		}
	}
	lifecycle, err := NewSenderLifecycle(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer lifecycle.StopRecovery()
	err = lifecycle.WaitReady(ctx)
	if authErr, ok := errors.AsType[*AuthorizationError](err); !ok || authErr.State != AuthorizationAnonymousDisallowed {
		t.Fatalf("WaitReady() = %v, want AuthorizationAnonymousDisallowed", err)
	}
	if src.invalidated.Load() != 1 {
		t.Fatalf("InvalidateAnonymous calls = %d, want 1", src.invalidated.Load())
	}
	if excluded.Authorization != AuthorizationAnonymousDisallowed || !excluded.AfterDial || !excluded.Terminal {
		t.Fatalf("excluded attempt = %+v, want terminal post-dial AuthorizationAnonymousDisallowed", excluded)
	}
}

type trackingAttemptControl struct {
	released       atomic.Int32
	releasedFailed atomic.Int32
}

func (c *trackingAttemptControl) Begin(context.Context, func(time.Time)) (AttemptPermit, error) {
	return &trackingAttemptPermit{control: c}, nil
}

func (*trackingAttemptControl) Unavailable() {}

type trackingAttemptPermit struct {
	control *trackingAttemptControl
}

func (*trackingAttemptPermit) Admit() bool { return true }

func (p *trackingAttemptPermit) Release() { p.control.released.Add(1) }

func (p *trackingAttemptPermit) ReleaseFailed() { p.control.releasedFailed.Add(1) }

func TestFreshAnonymousAccessDeniedReauthorizesWhenReservationRollsBack(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	const ticket = "fresh-account-ticket"
	var order []string
	var src *trackingAnonymousSource
	src = &trackingAnonymousSource{
		reserve: func() Authorization {
			if src.invalidated.Load() == 0 {
				return Authorization{
					State:     AuthorizationReady,
					Anonymous: true,
					Reservation: func(delivery serviceauthority.RegistrationDelivery) serviceauthority.ShareAttribution {
						if delivery != serviceauthority.RegistrationNotSent {
							t.Errorf("anonymous delivery = %v, want RegistrationNotSent", delivery)
						}
						if src.invalidated.Load() == 0 {
							order = append(order, "finish_before_invalidate")
						} else {
							order = append(order, "finish_after_invalidate")
						}
						return serviceauthority.ShareAttributionPending
					},
				}
			}
			return Authorization{
				State:  AuthorizationReady,
				Bearer: ticket,
				Reservation: func(delivery serviceauthority.RegistrationDelivery) serviceauthority.ShareAttribution {
					if delivery != serviceauthority.RegistrationMayHaveBeenSent {
						t.Errorf("account delivery = %v, want RegistrationMayHaveBeenSent", delivery)
					}
					return serviceauthority.ShareAttributionAccount
				},
			}
		},
	}
	var dialModes []v2.RegistrationMode
	var dialBearers []string
	dialer := &senderRelayTestDialer{dial: func(_ context.Context, cfg relayv2.SenderConfig) (SenderConnection, error) {
		dialModes = append(dialModes, cfg.Init.Mode)
		authHeader := cfg.Dial.Header.Get("Authorization")
		dialBearers = append(dialBearers, authHeader)
		if authHeader == "" {
			return SenderConnection{}, &relayv2.RelayError{Code: v2.ErrorAccessDenied}
		}
		return NewSenderConnection(blockingAcceptEndpoint()), nil
	}}
	clock := newSenderRelayTestClock()
	clock.wait = func(context.Context, time.Duration, <-chan struct{}) error {
		t.Error("reauthorization after stale anonymous refusal waited in retry backoff")
		return errors.New("unexpected backoff wait")
	}
	attempts := &trackingAttemptControl{}
	cfg := newSenderRelayTestConfig(t, nil, dialer, clock)
	cfg.Candidate.Authorization = src
	cfg.Attempts = attempts
	var mu sync.Mutex
	var observed []Attempt
	cfg.ObserveAttempt = func(attempt Attempt) {
		mu.Lock()
		observed = append(observed, attempt)
		mu.Unlock()
	}
	lifecycle, err := NewSenderLifecycle(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer lifecycle.StopRecovery()
	var regStates []RegistrationState
	lifecycle.ObserveRegistration(func(update RegistrationUpdate) {
		mu.Lock()
		regStates = append(regStates, update.State)
		mu.Unlock()
	})
	if err := lifecycle.WaitReady(ctx); err != nil {
		t.Fatalf("WaitReady() = %v, want success after reauthorization", err)
	}
	if !slices.Equal(order, []string{"finish_after_invalidate"}) {
		t.Fatalf("invalidation/reservation order = %v, want [finish_after_invalidate]", order)
	}
	if !slices.Equal(dialModes, []v2.RegistrationMode{v2.RegistrationFresh, v2.RegistrationFresh}) {
		t.Fatalf("dial modes = %v, want [Fresh Fresh]", dialModes)
	}
	if !slices.Equal(dialBearers, []string{"", "Bearer " + ticket}) {
		t.Fatalf("dial headers = %v, want [\"\" %q]", dialBearers, "Bearer "+ticket)
	}
	if attempts.releasedFailed.Load() != 0 || attempts.released.Load() != 2 {
		t.Fatalf("permits released=%d releasedFailed=%d, want 2 and 0", attempts.released.Load(), attempts.releasedFailed.Load())
	}
	mu.Lock()
	defer mu.Unlock()
	if slices.Contains(regStates, RegistrationRetrying) {
		t.Fatalf("registration states = %v, must not enter RegistrationRetrying on stale anonymous reauthorization", regStates)
	}
	for _, attempt := range observed {
		if attempt.State == AttemptFailed {
			t.Fatalf("unexpected AttemptFailed on stale anonymous reauthorization: %+v", attempt)
		}
		if attempt.State == AttemptAuthorization && attempt.Authorization == AuthorizationAnonymousDisallowed {
			t.Fatalf("unexpected AuthorizationAnonymousDisallowed on rolled-back attempt: %+v", attempt)
		}
	}
}

func TestFreshAnonymousAccessDeniedReauthorizationDoesNotTriggerZoneSubstitute(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	const (
		primaryURL    = "https://cn1.example"
		substituteURL = "https://cn2.example"
		ticket        = "account-ticket"
	)
	var substituteDialed atomic.Bool
	var src *trackingAnonymousSource
	src = &trackingAnonymousSource{
		reserve: func() Authorization {
			if src.invalidated.Load() == 0 {
				return Authorization{
					State:     AuthorizationReady,
					Anonymous: true,
					Reservation: func(serviceauthority.RegistrationDelivery) serviceauthority.ShareAttribution {
						return serviceauthority.ShareAttributionPending
					},
				}
			}
			return Authorization{State: AuthorizationReady, Bearer: ticket}
		},
	}
	plan := relayplan.Plan{
		Network: []relayplan.Candidate{{URL: primaryURL, Source: relayplan.Official, Zone: "cn"}},
		Standby: []relayplan.Candidate{{URL: substituteURL, Source: relayplan.Official, Zone: "cn"}},
	}
	set, err := NewPlannedSender(ctx, plan, func(_ context.Context, address string) (SenderEndpoint, error) {
		dialer := &senderRelayTestDialer{dial: func(_ context.Context, cfg relayv2.SenderConfig) (SenderConnection, error) {
			if address == substituteURL {
				substituteDialed.Store(true)
			}
			if cfg.Dial.Header.Get("Authorization") == "" {
				return SenderConnection{}, &relayv2.RelayError{Code: v2.ErrorAccessDenied}
			}
			return NewSenderConnection(blockingAcceptEndpoint()), nil
		}}
		cfg := newSenderRelayTestConfig(t, nil, dialer, nil)
		cfg.Candidate.PublicURL = address
		if address == primaryURL {
			cfg.Candidate.Authorization = src
		}
		return NewSenderLifecycle(cfg)
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer set.StopRecovery()
	if err := set.WaitReady(ctx); err != nil {
		t.Fatalf("WaitReady() = %v, want primary to recover with account ticket", err)
	}
	if set.ReadyRelayURL() != primaryURL {
		t.Fatalf("ReadyRelayURL() = %q, want %q", set.ReadyRelayURL(), primaryURL)
	}
	if substituteDialed.Load() {
		t.Fatal("stale anonymous reauthorization triggered zone_substitute")
	}
}

func TestFreshAdmissionRefusalPreservesBearerPriorityAndSkipsCleanupStop(t *testing.T) {
	const retryAfter = 250 * time.Millisecond
	const bearer = "owner-or-account-token"
	var deliveries []serviceauthority.RegistrationDelivery
	attempts := 0
	var dialModes []v2.RegistrationMode
	var dialHeaders []string
	dialer := &senderRelayTestDialer{dial: func(_ context.Context, cfg relayv2.SenderConfig) (SenderConnection, error) {
		attempts++
		dialModes = append(dialModes, cfg.Init.Mode)
		dialHeaders = append(dialHeaders, cfg.Dial.Header.Get("Authorization"))
		if attempts == 1 {
			return SenderConnection{}, &relayv2.RelayError{Code: v2.ErrorAdmission, RetryAfter: retryAfter}
		}
		return NewSenderConnection(blockingAcceptEndpoint()), nil
	}}
	clock := newSenderRelayTestClock()
	clock.wait = func(_ context.Context, delay time.Duration, _ <-chan struct{}) error {
		clock.mu.Lock()
		clock.now = clock.now.Add(delay)
		clock.mu.Unlock()
		return nil
	}
	cfg := newSenderRelayTestConfig(t, nil, dialer, clock)
	cfg.Candidate.Authorization = authorizationFunc(func() Authorization {
		return Authorization{
			State:  AuthorizationReady,
			Bearer: bearer,
			Reservation: func(delivery serviceauthority.RegistrationDelivery) serviceauthority.ShareAttribution {
				deliveries = append(deliveries, delivery)
				return serviceauthority.ShareAttributionAccount
			},
		}
	})
	lifecycle, err := NewSenderLifecycle(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer lifecycle.StopRecovery()
	if err := lifecycle.WaitReady(t.Context()); err != nil {
		t.Fatalf("WaitReady() = %v", err)
	}
	if !slices.Equal(dialModes, []v2.RegistrationMode{v2.RegistrationFresh, v2.RegistrationFresh}) {
		t.Fatalf("dial modes = %v, want [Fresh Fresh]", dialModes)
	}
	if !slices.Equal(dialHeaders, []string{"Bearer " + bearer, "Bearer " + bearer}) {
		t.Fatalf("dial headers = %v, want bearer on both attempts", dialHeaders)
	}
	if !slices.Equal(deliveries, []serviceauthority.RegistrationDelivery{
		serviceauthority.RegistrationNotSent,
		serviceauthority.RegistrationMayHaveBeenSent,
	}) {
		t.Fatalf("deliveries = %v, want [RegistrationNotSent RegistrationMayHaveBeenSent]", deliveries)
	}
	if waits := clock.Waits(); len(waits) != 1 || waits[0] != retryAfter {
		t.Fatalf("waits = %v, want [%v]", waits, retryAfter)
	}

	// Canceling after only fresh ErrorAdmission must not attempt a superfluous STOP.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	canceledDialer := &senderRelayTestDialer{dial: func(context.Context, relayv2.SenderConfig) (SenderConnection, error) {
		cancel()
		return SenderConnection{}, &relayv2.RelayError{Code: v2.ErrorAdmission, RetryAfter: retryAfter}
	}}
	canceledCfg := newSenderRelayTestConfig(t, nil, canceledDialer, newSenderRelayTestClock())
	canceledLifecycle, err := NewSenderLifecycle(canceledCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer canceledLifecycle.StopRecovery()
	if err := canceledLifecycle.WaitReady(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("WaitReady() = %v, want context.Canceled", err)
	}
	if err := canceledLifecycle.Cleanup(ctx); err != nil {
		t.Fatalf("Cleanup() = %v, want nil without STOP dial", err)
	}
}
