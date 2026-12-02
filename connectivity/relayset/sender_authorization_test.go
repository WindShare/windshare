package relayset

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/windshare/windshare/connectivity/relayplan"
	v2 "github.com/windshare/windshare/relay/protocol/v2"
	"github.com/windshare/windshare/transport/relayv2"
)

type authorizationFunc func() Authorization

func (source authorizationFunc) ReserveRegistrationAuthorization() Authorization { return source() }

func TestCandidateValidationDoesNotSelectDynamicAuthorization(t *testing.T) {
	config := newSenderRelayTestConfig(t, nil, nil, nil)
	config.Candidate.Authorization = authorizationFunc(func() Authorization {
		t.Fatal("candidate validation selected dynamic authorization")
		return Authorization{}
	})
	if _, err := PublicURLs([]Candidate{config.Candidate}); err != nil {
		t.Fatal(err)
	}
	lifecycle, err := NewSenderLifecycle(config)
	if err != nil {
		t.Fatal(err)
	}
	lifecycle.StopRecovery()
}

type attemptControlFunc func(context.Context) (AttemptPermit, error)

func (control attemptControlFunc) Begin(ctx context.Context) (AttemptPermit, error) {
	return control(ctx)
}
func (attemptControlFunc) Unavailable() {}

func TestFreshRegistrationReadsTicketAfterWaitingForAnAttemptSlot(t *testing.T) {
	source := &changingAuthorization{
		value: Authorization{State: AuthorizationReady, Bearer: "old-ticket"}, changed: make(chan struct{}),
	}
	endpoint := &senderRelayTestEndpoint{accept: func(context.Context) (*relayv2.Channel, error) { return nil, nil }}
	dialer := &senderRelayTestDialer{dial: func(context.Context, relayv2.SenderConfig) (SenderConnection, error) {
		return NewSenderConnection(endpoint), nil
	}}
	config := newSenderRelayTestConfig(t, nil, dialer, nil)
	config.Candidate.Authorization = source
	queued, admit := make(chan struct{}), make(chan struct{})
	config.Attempts = attemptControlFunc(func(ctx context.Context) (AttemptPermit, error) {
		close(queued)
		select {
		case <-admit:
			return nil, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	lifecycle, err := NewSenderLifecycle(config)
	if err != nil {
		t.Fatal(err)
	}
	defer lifecycle.StopRecovery()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- lifecycle.WaitReady(ctx) }()
	select {
	case <-queued:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	source.set(Authorization{State: AuthorizationReady, Bearer: "refreshed-ticket"})
	close(admit)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	calls, _ := dialer.Snapshot()
	if len(calls) != 1 || calls[0].Dial.Header.Get("Authorization") != "Bearer refreshed-ticket" {
		t.Fatal("first registration used a ticket from before the slot wait")
	}
}

func TestAccessUnavailableRetriesTheSamePublicationWithRefreshedTicket(t *testing.T) {
	const retryAfter = time.Second
	source := &changingAuthorization{
		value: Authorization{State: AuthorizationReady, Bearer: "old-ticket"}, changed: make(chan struct{}),
	}
	clock := newSenderRelayTestClock()
	clock.wait = func(ctx context.Context, delay time.Duration, _ <-chan struct{}) error {
		clock.mu.Lock()
		clock.now = clock.now.Add(delay)
		clock.mu.Unlock()
		source.set(Authorization{State: AuthorizationReady, Bearer: "refreshed-ticket"})
		return ctx.Err()
	}
	attempts := 0
	dialer := &senderRelayTestDialer{dial: func(context.Context, relayv2.SenderConfig) (SenderConnection, error) {
		attempts++
		if attempts == 1 {
			return SenderConnection{}, &relayv2.RelayError{Code: v2.ErrorAccessUnavailable, RetryAfter: retryAfter}
		}
		return NewSenderConnection(&senderRelayTestEndpoint{}), nil
	}}
	config := newSenderRelayTestConfig(t, nil, dialer, clock)
	config.Candidate.Authorization = source
	lifecycle, err := NewSenderLifecycle(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(lifecycle.StopRecovery)
	if err := lifecycle.WaitReady(t.Context()); err != nil {
		t.Fatal(err)
	}
	calls, _ := dialer.Snapshot()
	if len(calls) != 2 {
		t.Fatalf("registration attempts = %d, want 2", len(calls))
	}
	for index, bearer := range []string{"Bearer old-ticket", "Bearer refreshed-ticket"} {
		if calls[index].Init != config.Fresh || calls[index].Dial.Header.Get("Authorization") != bearer {
			t.Fatalf("attempt %d changed the publication or missed the current ticket", index+1)
		}
	}
	if waits := clock.Waits(); len(waits) != 1 || waits[0] != retryAfter {
		t.Fatalf("recovery waits = %v, want [%v]", waits, retryAfter)
	}
}

type changingAuthorization struct {
	mu      sync.Mutex
	value   Authorization
	changed chan struct{}
}

func (source *changingAuthorization) ReserveRegistrationAuthorization() Authorization {
	source.mu.Lock()
	defer source.mu.Unlock()
	value := source.value
	value.Changed = source.changed
	return value
}
func (source *changingAuthorization) set(value Authorization) {
	source.mu.Lock()
	defer source.mu.Unlock()
	source.value = value
	close(source.changed)
	source.changed = make(chan struct{})
}

func TestAuthorizationCompletionWakesOriginalPublicationOutsideHandshake(t *testing.T) {
	for _, state := range []AuthorizationState{AuthorizationPendingSetup, AuthorizationExpired, AuthorizationTemporaryFailure, AuthorizationUserActionRequired} {
		source := &changingAuthorization{value: Authorization{State: state}, changed: make(chan struct{})}
		endpoint := &senderRelayTestEndpoint{accept: func(context.Context) (*relayv2.Channel, error) { return nil, nil }}
		dialer := &senderRelayTestDialer{dial: func(context.Context, relayv2.SenderConfig) (SenderConnection, error) {
			return NewSenderConnection(endpoint), nil
		}}
		config := newSenderRelayTestConfig(t, nil, dialer, nil)
		config.Candidate.Authorization = source
		waiting := make(chan Attempt, 1)
		config.ObserveAttempt = func(attempt Attempt) {
			if attempt.State == AttemptAuthorization {
				waiting <- attempt
			}
		}
		lifecycle, err := NewSenderLifecycle(config)
		if err != nil {
			t.Fatal(err)
		}
		statuses := make(chan RegistrationState, 4)
		lifecycle.ObserveRegistration(func(state RegistrationState) { statuses <- state })
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		done := make(chan error, 1)
		go func() { done <- lifecycle.WaitReady(ctx) }()
		select {
		case attempt := <-waiting:
			if attempt.Authorization != state {
				t.Fatal(attempt)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		if got := <-statuses; got != RegistrationPending {
			t.Fatal(got)
		}
		if state == AuthorizationUserActionRequired {
			select {
			case got := <-statuses:
				if got != RegistrationNeedsUserAuthorization {
					t.Fatal(got)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		}
		calls, _ := dialer.Snapshot()
		if len(calls) != 0 {
			t.Fatal("pending credentials consumed a handshake")
		}
		source.set(Authorization{State: AuthorizationReady, Bearer: "cached-ticket"})
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		calls, _ = dialer.Snapshot()
		if len(calls) != 1 || calls[0].Init != config.Fresh ||
			!bytes.Equal(calls[0].Descriptor, config.Descriptor) ||
			calls[0].Dial.Header.Get("Authorization") != "Bearer cached-ticket" {
			t.Fatal("publication was recreated or lost authorization")
		}
		lifecycle.StopRecovery()
		cancel()
	}
}

func TestKnownAuthorizationDenialDoesNotDialOrFallBack(t *testing.T) {
	source := &changingAuthorization{value: Authorization{State: AuthorizationDenied, Cause: errors.New("account_blocked")}, changed: make(chan struct{})}
	dialer := &senderRelayTestDialer{dial: func(context.Context, relayv2.SenderConfig) (SenderConnection, error) {
		t.Fatal("denied authorization dialed")
		return SenderConnection{}, nil
	}}
	config := newSenderRelayTestConfig(t, nil, dialer, nil)
	config.Candidate.Authorization = source
	lifecycle, err := NewSenderLifecycle(config)
	if err != nil {
		t.Fatal(err)
	}
	defer lifecycle.StopRecovery()
	var denied *AuthorizationError
	if err := lifecycle.WaitReady(t.Context()); !errors.As(err, &denied) || denied.State != AuthorizationDenied {
		t.Fatal(err)
	}
	if got := denied.Error(); got != "registration authorization denied: account_blocked" {
		t.Fatalf("AuthorizationError.Error() = %q", got)
	}
	if got := (&AuthorizationError{State: AuthorizationDenied}).Error(); got != "registration authorization denied" {
		t.Fatalf("cause-less AuthorizationError.Error() = %q", got)
	}
}

func blockingAcceptEndpoint() *senderRelayTestEndpoint {
	return &senderRelayTestEndpoint{
		accept: func(ctx context.Context) (*relayv2.Channel, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}
}

func TestAnonymousDisallowedRetiresAccountOnlyRouteAndPreservesOtherReadyRoute(t *testing.T) {
	t.Run("pre-dial anonymous_disallowed retires route cleanly", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		const (
			euURL = "https://eu1.example"
			cnURL = "https://cn1.example"
		)
		cnExcluded := make(chan struct{})
		set, err := NewSender(ctx, []string{euURL, cnURL}, func(_ context.Context, address string) (SenderEndpoint, error) {
			dialer := &senderRelayTestDialer{dial: func(context.Context, relayv2.SenderConfig) (SenderConnection, error) {
				if address == cnURL {
					t.Errorf("pre-dial anonymous_disallowed dialed %s", address)
				}
				return NewSenderConnection(blockingAcceptEndpoint()), nil
			}}
			cfg := newSenderRelayTestConfig(t, nil, dialer, nil)
			cfg.Candidate.PublicURL = address
			if address == euURL {
				cfg.Candidate.Authorization = authorizationFunc(func() Authorization {
					return Authorization{State: AuthorizationReady, Anonymous: true}
				})
			} else {
				cfg.Candidate.Authorization = authorizationFunc(func() Authorization {
					return Authorization{State: AuthorizationAnonymousDisallowed, Cause: errors.New("account required")}
				})
				cfg.ObserveAttempt = func(attempt Attempt) {
					if attempt.State == AttemptAuthorization && attempt.Authorization == AuthorizationAnonymousDisallowed && attempt.Terminal {
						select {
						case <-cnExcluded:
						default:
							close(cnExcluded)
						}
					}
				}
			}
			return NewSenderLifecycle(cfg)
		})
		if err != nil {
			t.Fatal(err)
		}
		defer set.StopRecovery()
		if err := set.WaitReady(ctx); err != nil {
			t.Fatal(err)
		}
		<-cnExcluded
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			status := set.Status()
			if status.Availability.Available == 1 && status.Availability.Total == 1 && status.Availability.Terminal == 0 {
				break
			}
			time.Sleep(time.Millisecond)
		}
		status := set.Status()
		if status.Availability.Available != 1 || status.Availability.Total != 1 || status.Availability.Terminal != 0 {
			t.Fatalf("status = %+v, want Available=1 Total=1 Terminal=0", status)
		}
		if got := set.Registrations().Candidates; !slices.Equal(got, []string{euURL}) {
			t.Fatalf("candidates = %v, want [%s]", got, euURL)
		}
	})

	t.Run("post-dial anonymous AccessDenied classifies as anonymous_disallowed and retires route", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		const (
			euURL = "https://eu1.example"
			cnURL = "https://cn1.example"
		)
		cnAttempt := make(chan Attempt, 2)
		set, err := NewSender(ctx, []string{euURL, cnURL}, func(_ context.Context, address string) (SenderEndpoint, error) {
			dialer := &senderRelayTestDialer{dial: func(context.Context, relayv2.SenderConfig) (SenderConnection, error) {
				if address == cnURL {
					return SenderConnection{}, &relayv2.RelayError{Code: v2.ErrorAccessDenied}
				}
				return NewSenderConnection(blockingAcceptEndpoint()), nil
			}}
			cfg := newSenderRelayTestConfig(t, nil, dialer, nil)
			cfg.Candidate.PublicURL = address
			cfg.Candidate.Authorization = authorizationFunc(func() Authorization {
				return Authorization{State: AuthorizationReady, Anonymous: true}
			})
			if address == cnURL {
				cfg.ObserveAttempt = func(attempt Attempt) {
					if attempt.State == AttemptAuthorization {
						cnAttempt <- attempt
					}
				}
			}
			return NewSenderLifecycle(cfg)
		})
		if err != nil {
			t.Fatal(err)
		}
		defer set.StopRecovery()
		if err := set.WaitReady(ctx); err != nil {
			t.Fatal(err)
		}
		select {
		case got := <-cnAttempt:
			if got.Authorization != AuthorizationAnonymousDisallowed || !got.Terminal {
				t.Fatalf("cn attempt = %+v, want terminal anonymous_disallowed", got)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			status := set.Status()
			if status.Availability.Available == 1 && status.Availability.Total == 1 && status.Availability.Terminal == 0 {
				break
			}
			time.Sleep(time.Millisecond)
		}
		status := set.Status()
		if status.Availability.Available != 1 || status.Availability.Total != 1 || status.Availability.Terminal != 0 {
			t.Fatalf("status = %+v, want Available=1 Total=1 Terminal=0", status)
		}
	})

	t.Run("non-anonymous AccessDenied remains terminal failure", func(t *testing.T) {
		dialer := &senderRelayTestDialer{dial: func(context.Context, relayv2.SenderConfig) (SenderConnection, error) {
			return SenderConnection{}, &relayv2.RelayError{Code: v2.ErrorAccessDenied}
		}}
		cfg := newSenderRelayTestConfig(t, nil, dialer, nil)
		var failedAttempt Attempt
		cfg.ObserveAttempt = func(attempt Attempt) {
			if attempt.Terminal {
				failedAttempt = attempt
			}
		}
		lifecycle, err := NewSenderLifecycle(cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer lifecycle.StopRecovery()
		err = lifecycle.WaitReady(t.Context())
		if _, ok := errors.AsType[*AuthorizationError](err); ok {
			t.Fatalf("non-anonymous AccessDenied misclassified as AuthorizationError: %v", err)
		}
		if failedAttempt.State != AttemptFailed || !failedAttempt.Terminal {
			t.Fatalf("terminal attempt = %+v, want terminal AttemptFailed", failedAttempt)
		}
	})

	t.Run("sole anonymous_disallowed route fails closed", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		set, err := NewSender(ctx, []string{"https://cn1.example"}, func(_ context.Context, address string) (SenderEndpoint, error) {
			cfg := newSenderRelayTestConfig(t, nil, &senderRelayTestDialer{}, nil)
			cfg.Candidate.PublicURL = address
			cfg.Candidate.Authorization = authorizationFunc(func() Authorization {
				return Authorization{State: AuthorizationAnonymousDisallowed, Cause: errors.New("account required")}
			})
			return NewSenderLifecycle(cfg)
		})
		if err != nil {
			t.Fatal(err)
		}
		defer set.StopRecovery()
		if err := set.WaitReady(ctx); err == nil {
			t.Fatal("WaitReady() = nil, want AuthorizationAnonymousDisallowed")
		} else if authErr, ok := errors.AsType[*AuthorizationError](err); !ok || authErr.State != AuthorizationAnonymousDisallowed {
			t.Fatalf("WaitReady() = %v, want AuthorizationAnonymousDisallowed", err)
		}
		if status := set.Status(); status.Availability.Total != 1 || status.Availability.Terminal != 1 {
			t.Fatalf("sole route status = %+v, want Total=1 Terminal=1", status)
		}
	})

	t.Run("pre-publication anonymous_disallowed substitutes standby zone route", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		const (
			euURL  = "https://eu1.example"
			cn1URL = "https://cn1.example"
			cn2URL = "https://cn2.example"
		)
		releaseEU := make(chan struct{})
		cn2Dialed := make(chan struct{})
		plan := relayplan.Plan{
			Network: []relayplan.Candidate{
				{URL: euURL, Source: relayplan.Official, Zone: "global"},
				{URL: cn1URL, Source: relayplan.Official, Zone: "cn"},
			},
			Standby: []relayplan.Candidate{
				{URL: cn2URL, Source: relayplan.Official, Zone: "cn"},
			},
		}
		set, err := NewPlannedSender(ctx, plan, func(_ context.Context, address string) (SenderEndpoint, error) {
			dialer := &senderRelayTestDialer{dial: func(dialCtx context.Context, _ relayv2.SenderConfig) (SenderConnection, error) {
				if address == euURL {
					select {
					case <-releaseEU:
					case <-dialCtx.Done():
						return SenderConnection{}, dialCtx.Err()
					}
				}
				if address == cn2URL {
					select {
					case <-cn2Dialed:
					default:
						close(cn2Dialed)
					}
				}
				return NewSenderConnection(blockingAcceptEndpoint()), nil
			}}
			cfg := newSenderRelayTestConfig(t, nil, dialer, nil)
			cfg.Candidate.PublicURL = address
			if address == cn1URL {
				cfg.Candidate.Authorization = authorizationFunc(func() Authorization {
					return Authorization{State: AuthorizationAnonymousDisallowed, Cause: errors.New("account required")}
				})
			} else {
				cfg.Candidate.Authorization = authorizationFunc(func() Authorization {
					return Authorization{State: AuthorizationReady, Anonymous: true}
				})
			}
			return NewSenderLifecycle(cfg)
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer set.StopRecovery()
		select {
		case <-cn2Dialed:
		case <-ctx.Done():
			t.Fatal("standby cn2 was not substituted for anonymous_disallowed cn1")
		}
		close(releaseEU)
		if err := set.WaitReady(ctx); err != nil {
			t.Fatal(err)
		}
	})
}
