package relayset

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/windshare/windshare/connectivity/relayplan"
	v2 "github.com/windshare/windshare/relay/protocol/v2"
	"github.com/windshare/windshare/transport/relayv2"
)

type trackingAnonymousSource struct {
	reserve         func() Authorization
	reserveRecovery func() Authorization
	invalidated     atomic.Int32
}

func (s *trackingAnonymousSource) ReserveRegistrationAuthorization() Authorization {
	return s.reserve()
}

func (s *trackingAnonymousSource) ReserveRecoveryAuthorization() Authorization {
	if s.reserveRecovery != nil {
		return s.reserveRecovery()
	}
	return s.reserve()
}

func (s *trackingAnonymousSource) InvalidateAnonymous() {
	s.invalidated.Add(1)
}

func (*trackingAnonymousSource) EligibleForShare() bool { return true }

type authorizationFunc func() Authorization

func (source authorizationFunc) ReserveRegistrationAuthorization() Authorization { return source() }
func (source authorizationFunc) ReserveRecoveryAuthorization() Authorization     { return source() }
func (authorizationFunc) InvalidateAnonymous()                                   {}
func (authorizationFunc) EligibleForShare() bool                                 { return true }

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

func (control attemptControlFunc) Begin(ctx context.Context, _ func(time.Time)) (AttemptPermit, error) {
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
func (source *changingAuthorization) ReserveRecoveryAuthorization() Authorization {
	return source.ReserveRegistrationAuthorization()
}
func (*changingAuthorization) InvalidateAnonymous()   {}
func (*changingAuthorization) EligibleForShare() bool { return true }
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
		lifecycle.ObserveRegistration(func(update RegistrationUpdate) { statuses <- update.State })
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

	t.Run("post-dial anonymous AccessDenied closes dial attempt as failed and retires route", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		const (
			euURL = "https://eu1.example"
			cnURL = "https://cn1.example"
		)
		var cnMu sync.Mutex
		var cnStates []AttemptState
		cnExcluded := make(chan Attempt, 2)
		cnSource := &trackingAnonymousSource{
			reserve: func() Authorization { return Authorization{State: AuthorizationReady, Anonymous: true} },
		}
		cnClock := newSenderRelayTestClock()
		const dialDuration = 250 * time.Millisecond
		set, err := NewSender(ctx, []string{euURL, cnURL}, func(_ context.Context, address string) (SenderEndpoint, error) {
			dialer := &senderRelayTestDialer{dial: func(context.Context, relayv2.SenderConfig) (SenderConnection, error) {
				if address == cnURL {
					cnClock.mu.Lock()
					cnClock.now = cnClock.now.Add(dialDuration)
					cnClock.mu.Unlock()
					return SenderConnection{}, &relayv2.RelayError{Code: v2.ErrorAccessDenied}
				}
				return NewSenderConnection(blockingAcceptEndpoint()), nil
			}}
			var clock Clock
			if address == cnURL {
				clock = cnClock
			}
			cfg := newSenderRelayTestConfig(t, nil, dialer, clock)
			cfg.Candidate.PublicURL = address
			if address == cnURL {
				cfg.Candidate.Authorization = cnSource
				cfg.ObserveAttempt = func(attempt Attempt) {
					cnMu.Lock()
					cnStates = append(cnStates, attempt.State)
					cnMu.Unlock()
					if attempt.State == AttemptAuthorization && attempt.Terminal {
						cnExcluded <- attempt
					}
				}
			} else {
				cfg.Candidate.Authorization = authorizationFunc(func() Authorization {
					return Authorization{State: AuthorizationReady, Anonymous: true}
				})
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
		case got := <-cnExcluded:
			if got.Authorization != AuthorizationAnonymousDisallowed || !got.Terminal || got.Generation != 0 ||
				!got.AfterDial || got.Duration != dialDuration || got.HandshakeDuration != 0 {
				t.Fatalf("cn attempt = %+v, want terminal post-dial AttemptAuthorization(AuthorizationAnonymousDisallowed) at gen 0 with duration %v and zero HandshakeDuration", got, dialDuration)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		if cnSource.invalidated.Load() != 1 {
			t.Fatalf("InvalidateAnonymous calls = %d, want 1", cnSource.invalidated.Load())
		}
		cnMu.Lock()
		gotStates := slices.Clone(cnStates)
		cnMu.Unlock()
		if !slices.Contains(gotStates, AttemptStarted) || !slices.Contains(gotStates, AttemptAuthorization) || slices.Contains(gotStates, AttemptFailed) {
			t.Fatalf("cn attempt states = %v, want AttemptStarted + AttemptAuthorization without AttemptFailed", gotStates)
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

	t.Run("post-freeze anonymous_disallowed stays terminal without shrinking Total", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		const (
			euURL = "https://eu1.example"
			cnURL = "https://cn1.example"
		)
		releaseCN := make(chan struct{})
		set, err := NewSender(ctx, []string{euURL, cnURL}, func(_ context.Context, address string) (SenderEndpoint, error) {
			dialer := &senderRelayTestDialer{dial: func(dialCtx context.Context, _ relayv2.SenderConfig) (SenderConnection, error) {
				if address == cnURL {
					select {
					case <-releaseCN:
						return SenderConnection{}, &relayv2.RelayError{Code: v2.ErrorAccessDenied}
					case <-dialCtx.Done():
						return SenderConnection{}, dialCtx.Err()
					}
				}
				return NewSenderConnection(blockingAcceptEndpoint()), nil
			}}
			cfg := newSenderRelayTestConfig(t, nil, dialer, nil)
			cfg.Candidate.PublicURL = address
			cfg.Candidate.Authorization = authorizationFunc(func() Authorization {
				return Authorization{State: AuthorizationReady, Anonymous: true}
			})
			return NewSenderLifecycle(cfg)
		})
		if err != nil {
			t.Fatal(err)
		}
		defer set.StopRecovery()
		if err := set.WaitReady(ctx); err != nil {
			t.Fatal(err)
		}
		// Freeze published link candidates while cn1 is still in flight (Decision 1B).
		frozen := set.FreezeRegistrations(nil)
		if len(frozen.Candidates) != 2 {
			t.Fatalf("frozen candidates = %v, want 2", frozen.Candidates)
		}
		close(releaseCN)
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			if set.Status().Availability.Terminal == 1 {
				break
			}
			time.Sleep(time.Millisecond)
		}
		status := set.Status()
		if status.Availability.Available != 1 || status.Availability.Total != 2 || status.Availability.Terminal != 1 {
			t.Fatalf("post-freeze status = %+v, want Available=1 Total=2 Terminal=1", status)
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

	t.Run("pre-publication anonymous_disallowed retires without zone_substitute", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		const (
			euURL  = "https://eu1.example"
			cn1URL = "https://cn1.example"
			cn2URL = "https://cn2.example"
		)
		releaseEU := make(chan struct{})
		var cn2Dialed atomic.Bool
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
				if address == cn2URL {
					cn2Dialed.Store(true)
					return SenderConnection{}, &relayv2.RelayError{Code: v2.ErrorAccessDenied}
				}
				select {
				case <-releaseEU:
					return NewSenderConnection(blockingAcceptEndpoint()), nil
				case <-dialCtx.Done():
					return SenderConnection{}, dialCtx.Err()
				}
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
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			if set.Status().Availability.Total == 1 {
				break
			}
			time.Sleep(time.Millisecond)
		}
		if cn2Dialed.Load() {
			t.Fatal("anonymous_disallowed cn1 promoted same-zone standby cn2 via zone_substitute")
		}
		close(releaseEU)
		if err := set.WaitReady(ctx); err != nil {
			t.Fatal(err)
		}
		if cn2Dialed.Load() {
			t.Fatal("standby cn2 was dialed after eu1 succeeded")
		}
	})

	t.Run("retired anonymous_disallowed route does not hijack sibling transport failure", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		const (
			euURL = "https://eu1.example"
			cnURL = "https://cn1.example"
		)
		releaseEU := make(chan struct{})
		set, err := NewSender(ctx, []string{euURL, cnURL}, func(_ context.Context, address string) (SenderEndpoint, error) {
			dialer := &senderRelayTestDialer{dial: func(dialCtx context.Context, _ relayv2.SenderConfig) (SenderConnection, error) {
				select {
				case <-releaseEU:
					return SenderConnection{}, relayv2.ErrProtocol
				case <-dialCtx.Done():
					return SenderConnection{}, dialCtx.Err()
				}
			}}
			cfg := newSenderRelayTestConfig(t, nil, dialer, nil)
			cfg.Candidate.PublicURL = address
			if address == cnURL {
				cfg.Candidate.Authorization = authorizationFunc(func() Authorization {
					return Authorization{State: AuthorizationAnonymousDisallowed, Cause: errors.New("account required")}
				})
			} else {
				cfg.Candidate.Authorization = authorizationFunc(func() Authorization {
					return Authorization{State: AuthorizationReady, Anonymous: true}
				})
			}
			return NewSenderLifecycle(cfg)
		})
		if err != nil {
			t.Fatal(err)
		}
		defer set.StopRecovery()
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			if set.Status().Availability.Total == 1 {
				break
			}
			time.Sleep(time.Millisecond)
		}
		close(releaseEU)
		waitErr := set.WaitReady(ctx)
		if !errors.Is(waitErr, relayv2.ErrProtocol) {
			t.Fatalf("WaitReady() = %v, want relayv2.ErrProtocol", waitErr)
		}
		if _, hasAuthErr := errors.AsType[*AuthorizationError](waitErr); hasAuthErr {
			t.Fatalf("retired cn1 AuthorizationAnonymousDisallowed leaked into WaitReady error: %v", waitErr)
		}
	})

	t.Run("late anonymous_disallowed after sibling transport failure still preserves sibling error", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		const (
			euURL = "https://eu1.example"
			cnURL = "https://cn1.example"
		)
		releaseCN := make(chan struct{})
		euFailed := make(chan struct{})
		set, err := NewSender(ctx, []string{euURL, cnURL}, func(_ context.Context, address string) (SenderEndpoint, error) {
			dialer := &senderRelayTestDialer{dial: func(context.Context, relayv2.SenderConfig) (SenderConnection, error) {
				return SenderConnection{}, relayv2.ErrProtocol
			}}
			cfg := newSenderRelayTestConfig(t, nil, dialer, nil)
			cfg.Candidate.PublicURL = address
			if address == euURL {
				cfg.Candidate.Authorization = authorizationFunc(func() Authorization {
					return Authorization{State: AuthorizationReady, Anonymous: true}
				})
				cfg.ObserveAttempt = func(attempt Attempt) {
					if attempt.Terminal {
						select {
						case <-euFailed:
						default:
							close(euFailed)
						}
					}
				}
			} else {
				cfg.Candidate.Authorization = authorizationFunc(func() Authorization {
					select {
					case <-releaseCN:
						return Authorization{State: AuthorizationAnonymousDisallowed, Cause: errors.New("account required")}
					default:
						return Authorization{State: AuthorizationPendingAttribution, Changed: releaseCN}
					}
				})
			}
			return NewSenderLifecycle(cfg)
		})
		if err != nil {
			t.Fatal(err)
		}
		defer set.StopRecovery()
		<-euFailed
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			if set.Status().Availability.Terminal == 1 {
				break
			}
			time.Sleep(time.Millisecond)
		}
		close(releaseCN)
		waitErr := set.WaitReady(ctx)
		if !errors.Is(waitErr, relayv2.ErrProtocol) {
			t.Fatalf("WaitReady() = %v, want relayv2.ErrProtocol", waitErr)
		}
		if _, hasAuthErr := errors.AsType[*AuthorizationError](waitErr); hasAuthErr {
			t.Fatalf("late cn1 AuthorizationAnonymousDisallowed hijacked earlier eu1 transport error: %v", waitErr)
		}
	})

	t.Run("post-publication anonymous AccessDenied remains terminal recovery failure", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		var dialCount int
		firstDropped := make(chan struct{})
		dialer := &senderRelayTestDialer{dial: func(_ context.Context, cfg relayv2.SenderConfig) (SenderConnection, error) {
			dialCount++
			switch dialCount {
			case 1:
				return NewSenderConnection(&senderRelayTestEndpoint{
					accept: func(context.Context) (*relayv2.Channel, error) {
						<-firstDropped
						return nil, relayv2.ErrClosed
					},
				}), nil
			case 2:
				// RESUME reports NotFound so the lifecycle performs a fresh anonymous REGISTER.
				return SenderConnection{}, &relayv2.RelayError{Code: v2.ErrorNotFound}
			default:
				return SenderConnection{}, &relayv2.RelayError{Code: v2.ErrorAccessDenied}
			}
		}}
		cfg := newSenderRelayTestConfig(t, nil, dialer, nil)
		cfg.Candidate.Authorization = authorizationFunc(func() Authorization {
			return Authorization{State: AuthorizationReady, Anonymous: true}
		})
		var terminalAttempt Attempt
		cfg.ObserveAttempt = func(attempt Attempt) {
			if attempt.Terminal {
				terminalAttempt = attempt
			}
		}
		lifecycle, err := NewSenderLifecycle(cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer lifecycle.StopRecovery()
		if err := lifecycle.WaitReady(ctx); err != nil {
			t.Fatal(err)
		}
		close(firstDropped)
		_, err = lifecycle.Accept(ctx)
		if _, isAuth := errors.AsType[*AuthorizationError](err); isAuth {
			t.Fatalf("post-publication anonymous AccessDenied misclassified as AuthorizationError: %v", err)
		}
		if relayErr, ok := errors.AsType[*relayv2.RelayError](err); !ok || relayErr.Code != v2.ErrorAccessDenied {
			t.Fatalf("post-publication Accept err = %v, want RelayError(AccessDenied)", err)
		}
		if terminalAttempt.State != AttemptFailed || !terminalAttempt.Terminal || terminalAttempt.Generation == 0 {
			t.Fatalf("terminal attempt = %+v, want terminal AttemptFailed with Generation>0", terminalAttempt)
		}
	})

	t.Run("post-publication recovery uses ReserveRecoveryAuthorization and preserves AttemptAuthorization generation", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		var dialCount, initialCalls, recoveryCalls int
		firstDropped := make(chan struct{})
		dialer := &senderRelayTestDialer{dial: func(_ context.Context, _ relayv2.SenderConfig) (SenderConnection, error) {
			dialCount++
			switch dialCount {
			case 1:
				return NewSenderConnection(&senderRelayTestEndpoint{
					accept: func(context.Context) (*relayv2.Channel, error) {
						<-firstDropped
						return nil, relayv2.ErrClosed
					},
				}), nil
			case 2:
				return SenderConnection{}, &relayv2.RelayError{Code: v2.ErrorNotFound}
			default:
				t.Errorf("unexpected dial %d after terminal recovery auth error", dialCount)
				return SenderConnection{}, errors.New("unexpected dial")
			}
		}}
		cfg := newSenderRelayTestConfig(t, nil, dialer, nil)
		cfg.Candidate.Authorization = &trackingAnonymousSource{
			reserve: func() Authorization {
				initialCalls++
				return Authorization{State: AuthorizationReady, Anonymous: true}
			},
			reserveRecovery: func() Authorization {
				recoveryCalls++
				return Authorization{State: AuthorizationAnonymousDisallowed, Cause: errors.New("policy changed to account-only")}
			},
		}
		var terminalAttempt Attempt
		cfg.ObserveAttempt = func(attempt Attempt) {
			if attempt.Terminal {
				terminalAttempt = attempt
			}
		}
		lifecycle, err := NewSenderLifecycle(cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer lifecycle.StopRecovery()
		if err := lifecycle.WaitReady(ctx); err != nil {
			t.Fatal(err)
		}
		close(firstDropped)
		_, err = lifecycle.Accept(ctx)
		if authErr, ok := errors.AsType[*AuthorizationError](err); !ok || authErr.State != AuthorizationAnonymousDisallowed {
			t.Fatalf("post-publication Accept err = %v, want AuthorizationAnonymousDisallowed", err)
		}
		if initialCalls != 1 || recoveryCalls != 1 {
			t.Fatalf("auth calls initial=%d recovery=%d, want 1 and 1", initialCalls, recoveryCalls)
		}
		if terminalAttempt.State != AttemptAuthorization || terminalAttempt.Authorization != AuthorizationAnonymousDisallowed || !terminalAttempt.Terminal || terminalAttempt.Generation == 0 {
			t.Fatalf("terminal attempt = %+v, want terminal AttemptAuthorization(anonymous_disallowed) with Generation>0", terminalAttempt)
		}
		// Terminal pre-dial auth errors must latch terminalErr without re-invoking the source.
		if _, again := lifecycle.Accept(ctx); again == nil || recoveryCalls != 1 {
			t.Fatalf("second Accept = %v with recoveryCalls=%d, want latched terminal error and recoveryCalls=1", again, recoveryCalls)
		}
	})

	t.Run("anonymous_disallowed after sibling terminal fails closed without retiring", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		const (
			euURL = "https://eu1.example"
			cnURL = "https://cn1.example"
		)
		releaseCN := make(chan struct{})
		euTerminal := make(chan struct{})
		set, err := NewSender(ctx, []string{euURL, cnURL}, func(_ context.Context, address string) (SenderEndpoint, error) {
			dialer := &senderRelayTestDialer{dial: func(context.Context, relayv2.SenderConfig) (SenderConnection, error) {
				return SenderConnection{}, &relayv2.RelayError{Code: v2.ErrorStopped}
			}}
			cfg := newSenderRelayTestConfig(t, nil, dialer, nil)
			cfg.Candidate.PublicURL = address
			if address == euURL {
				cfg.ObserveAttempt = func(attempt Attempt) {
					if attempt.Terminal {
						select {
						case <-euTerminal:
						default:
							close(euTerminal)
						}
					}
				}
			} else {
				cfg.Candidate.Authorization = authorizationFunc(func() Authorization {
					select {
					case <-releaseCN:
						return Authorization{State: AuthorizationAnonymousDisallowed, Cause: errors.New("account required")}
					default:
						return Authorization{State: AuthorizationPendingAttribution, Changed: releaseCN}
					}
				})
			}
			return NewSenderLifecycle(cfg)
		})
		if err != nil {
			t.Fatal(err)
		}
		defer set.StopRecovery()
		<-euTerminal
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			if set.Status().Availability.Terminal == 1 {
				break
			}
			time.Sleep(time.Millisecond)
		}
		close(releaseCN)
		if err := set.WaitReady(ctx); err == nil {
			t.Fatal("WaitReady() = nil, want failure")
		}
		if status := set.Status(); status.Availability.Total != 2 || status.Availability.Terminal != 2 {
			t.Fatalf("status = %+v, want Total=2 Terminal=2", status)
		}
	})

	t.Run("anonymous_disallowed marks route terminal before community standby fallback", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		const (
			euURL   = "https://eu1.example"
			cnURL   = "https://cn1.example"
			commURL = "https://comm1.example"
		)
		euWaiting := make(chan struct{})
		releaseCN := make(chan struct{})
		commDialed := make(chan struct{})
		plan := relayplan.Plan{
			Network: []relayplan.Candidate{
				{URL: euURL, Source: relayplan.Official, Zone: "global"},
				{URL: cnURL, Source: relayplan.Official, Zone: "cn"},
			},
			Standby: []relayplan.Candidate{
				{URL: commURL, Source: relayplan.Community},
			},
		}
		set, err := NewPlannedSender(ctx, plan, func(_ context.Context, address string) (SenderEndpoint, error) {
			dialer := &senderRelayTestDialer{dial: func(context.Context, relayv2.SenderConfig) (SenderConnection, error) {
				if address == commURL {
					select {
					case <-commDialed:
					default:
						close(commDialed)
					}
				}
				return NewSenderConnection(blockingAcceptEndpoint()), nil
			}}
			cfg := newSenderRelayTestConfig(t, nil, dialer, nil)
			cfg.Candidate.PublicURL = address
			switch address {
			case euURL:
				cfg.Candidate.Authorization = authorizationFunc(func() Authorization {
					return Authorization{State: AuthorizationPendingSetup, Changed: make(chan struct{})}
				})
				cfg.ObserveAttempt = func(attempt Attempt) {
					if attempt.State == AttemptAuthorization && attempt.Authorization == AuthorizationPendingSetup {
						select {
						case <-euWaiting:
						default:
							close(euWaiting)
						}
					}
				}
			case cnURL:
				cfg.Candidate.Authorization = authorizationFunc(func() Authorization {
					select {
					case <-releaseCN:
						return Authorization{State: AuthorizationAnonymousDisallowed, Cause: errors.New("account required")}
					default:
						return Authorization{State: AuthorizationPendingAttribution, Changed: releaseCN}
					}
				})
			}
			return NewSenderLifecycle(cfg)
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer set.StopRecovery()
		<-euWaiting
		close(releaseCN)
		select {
		case <-commDialed:
		case <-ctx.Done():
			t.Fatal("community standby was not promoted after cn1 failed with anonymous_disallowed")
		}
		if err := set.WaitReady(ctx); err != nil {
			t.Fatal(err)
		}
		if got := set.ReadyRelayURL(); got != commURL {
			t.Fatalf("ReadyRelayURL() = %q, want %q", got, commURL)
		}
	})

	t.Run("anonymous_disallowed marks route terminal before wave fallback drops excess routes", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		// Six configured routes leave limit = MaximumEndpoints - 6 = 2 network slots.
		// Active network has [eu1 (retrying), cn1 (anonymous_disallowed)] and standby has [canary1].
		// Wave fallback needs drop = 2 + 1 - 2 = 1 and must retire terminal cn1, keeping retrying eu1.
		var configured []relayplan.Candidate
		for i := range MaximumEndpoints - 2 {
			configured = append(configured, relayplan.Candidate{URL: "https://cfg" + string(rune('1'+i)) + ".example"})
		}
		const (
			euURL     = "https://eu1.example"
			cnURL     = "https://cn1.example"
			canaryURL = "https://canary1.example"
		)
		euRetrying := make(chan struct{})
		releaseCN := make(chan struct{})
		canaryDialed := make(chan struct{})
		plan := relayplan.Plan{
			Configured: configured,
			Network: []relayplan.Candidate{
				{URL: euURL, Source: relayplan.Official, Zone: "global"},
				{URL: cnURL, Source: relayplan.Official, Zone: "cn"},
			},
			Standby: []relayplan.Candidate{
				{URL: canaryURL, Source: relayplan.Official, Zone: "global", Canary: true},
			},
		}
		set, err := NewPlannedSender(ctx, plan, func(_ context.Context, address string) (SenderEndpoint, error) {
			dialer := &senderRelayTestDialer{dial: func(dialCtx context.Context, _ relayv2.SenderConfig) (SenderConnection, error) {
				switch address {
				case euURL:
					return SenderConnection{}, errors.New("temporary dial error")
				case canaryURL:
					select {
					case <-canaryDialed:
					default:
						close(canaryDialed)
					}
					return NewSenderConnection(blockingAcceptEndpoint()), nil
				default:
					<-dialCtx.Done()
					return SenderConnection{}, dialCtx.Err()
				}
			}}
			cfg := newSenderRelayTestConfig(t, nil, dialer, nil)
			cfg.Candidate.PublicURL = address
			switch address {
			case euURL:
				cfg.ObserveAttempt = func(attempt Attempt) {
					// AttemptFailed fires after markRetrying updates Sender registration state.
					if attempt.State == AttemptFailed {
						select {
						case <-euRetrying:
						default:
							close(euRetrying)
						}
					}
				}
			case cnURL:
				cfg.Candidate.Authorization = authorizationFunc(func() Authorization {
					select {
					case <-releaseCN:
						return Authorization{State: AuthorizationAnonymousDisallowed, Cause: errors.New("account required")}
					default:
						return Authorization{State: AuthorizationPendingAttribution, Changed: releaseCN}
					}
				})
			}
			return NewSenderLifecycle(cfg)
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer set.StopRecovery()
		<-euRetrying
		close(releaseCN)
		select {
		case <-canaryDialed:
		case <-ctx.Done():
			t.Fatal("canary wave did not start after eu1 retrying + cn1 anonymous_disallowed")
		}
		if err := set.WaitReady(ctx); err != nil {
			t.Fatal(err)
		}
		candidates := set.Registrations().Candidates
		if !slices.Contains(candidates, euURL) || !slices.Contains(candidates, canaryURL) || slices.Contains(candidates, cnURL) {
			t.Fatalf("wave fallback retired wrong route: candidates=%v, want %s and %s without %s", candidates, euURL, canaryURL, cnURL)
		}
	})
}
