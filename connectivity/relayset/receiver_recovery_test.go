package relayset

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/core/framechannel"
	"github.com/windshare/windshare/core/link"
	"github.com/windshare/windshare/core/liveshare"
	"github.com/windshare/windshare/core/session"
	"github.com/windshare/windshare/core/session/protocolsession"
	receiversession "github.com/windshare/windshare/core/session/receiversession"
	transferfault "github.com/windshare/windshare/core/transfer/fault"
	v2 "github.com/windshare/windshare/relay/protocol/v2"
	"github.com/windshare/windshare/transport/relayv2"
)

func receiverUnavailableConfig(endpoints ...string) ReceiverConfig {
	raw := make([]byte, v2.ShareIDBytes)
	raw[0] = 1
	return ReceiverConfig{Receiver: liveshare.ReceiverConfig{
		Capability: link.Link{ShareID: base64.RawURLEncoding.EncodeToString(raw), Relays: endpoints},
	}, Dial: func(context.Context, relayv2.ReceiverConfig) (ReceiverConnection, error) {
		return nil, &relayv2.RelayError{Code: v2.ErrorNotFound}
	}}
}

func TestReceiverRecoveryLongOutagePreservesEndpointDecisions(t *testing.T) {
	const outageWindow = 3 * time.Minute
	clock := &receiverFakeClock{now: time.Unix(1, 0)}
	var stoppedCalls, availableCalls atomic.Int32
	var mu sync.Mutex
	var observations []ReceiverRecoveryObservation
	recovery, err := NewReceiverRecovery(ReceiverRecoveryOptions{
		Clock: clock, WaitTimeout: outageWindow,
		Jitter: func(delay time.Duration) time.Duration { return delay },
		Observe: func(value ReceiverRecoveryObservation) {
			mu.Lock()
			defer mu.Unlock()
			observations = append(observations, value)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	config := receiverUnavailableConfig("available", "stopped")
	config.Dial = func(_ context.Context, config relayv2.ReceiverConfig) (ReceiverConnection, error) {
		if config.RelayBaseURL == "stopped" {
			stoppedCalls.Add(1)
			return nil, &relayv2.RelayError{Code: v2.ErrorStopped}
		}
		availableCalls.Add(1)
		return nil, &relayv2.RelayError{Code: v2.ErrorNotFound}
	}
	// Expiring two caller windows exercises replacement decisions without a
	// successful network handshake: temporary failures retain retry authority.
	for range 2 {
		before := availableCalls.Load()
		started := clock.Now()
		set, err := recovery.Replace(t.Context(), config)
		if set != nil || !errors.Is(err, ErrReceiverWaitExpired) || errors.Is(err, ErrReceiverShareStopped) {
			t.Fatal(set, err)
		}
		if clock.Now().Sub(started) != outageWindow || availableCalls.Load()-before < 4 || stoppedCalls.Load() != 1 {
			t.Fatalf("elapsed=%s available=%d stopped=%d", clock.Now().Sub(started), availableCalls.Load(), stoppedCalls.Load())
		}
		eligible, err := recovery.endpoints(config.Receiver.Capability.Relays)
		if err != nil || len(eligible) != 1 || eligible[0] != "available" {
			t.Fatal(eligible, err)
		}
	}
	if !slices.Contains(clock.waits, receiverSlowRetryDelay) {
		t.Fatal("fast recovery never transitioned to slow waiting", clock.waits)
	}
	mu.Lock()
	defer mu.Unlock()
	var waiting bool
	var previousAttempt uint32
	for _, value := range observations {
		if value.Phase == ReceiverRecoveryWaiting && value.Endpoint == "available" {
			waiting = true
		}
		if value.Phase == ReceiverRecoveryConnecting && value.Endpoint == "available" {
			if value.Attempt != previousAttempt+1 {
				t.Fatalf("attempt history reset across caller windows: previous=%d next=%d", previousAttempt, value.Attempt)
			}
			previousAttempt = value.Attempt
		}
		if value.Phase == ReceiverRecoveryWaiting && value.Endpoint == "stopped" {
			t.Fatal("stopped relay entered retry waiting")
		}
	}
	if !waiting {
		t.Fatal("no waiting observation")
	}
}

func TestReceiverRecoveryWaitLimitAndCallerScope(t *testing.T) {
	for _, first := range []bool{true, false} {
		t.Run(map[bool]string{true: "first", false: "replacement"}[first], func(t *testing.T) {
			clock := &receiverFakeClock{now: time.Unix(1, 0)}
			recovery, err := NewReceiverRecovery(ReceiverRecoveryOptions{
				Clock: clock, WaitTimeout: 3 * time.Second, Jitter: func(delay time.Duration) time.Duration { return delay },
			})
			if err != nil {
				t.Fatal(err)
			}
			config := receiverUnavailableConfig("one")
			open := recovery.Replace
			expected := ErrReceiverWaitExpired
			if first {
				open, expected = recovery.Join, ErrReceiverUnavailable
			}
			set, err := open(context.Background(), config)
			if set != nil || !errors.Is(err, expected) || errors.Is(err, context.Canceled) {
				t.Fatal(set, err)
			}
			if clock.Now() != time.Unix(4, 0) {
				t.Fatal(clock.Now())
			}
			// The configured duration is per outage, not time since the first invocation.
			_, err = open(context.Background(), config)
			if !errors.Is(err, expected) || clock.Now() != time.Unix(7, 0) {
				t.Fatal(err, clock.Now())
			}
		})
	}
	recovery, _ := NewReceiverRecovery(ReceiverRecoveryOptions{})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if set, err := recovery.Replace(ctx, receiverUnavailableConfig("one")); set != nil || !errors.Is(err, context.Canceled) {
		t.Fatal(set, err)
	}
}

func TestReceiverRecoveryTerminalErrorsNeverWait(t *testing.T) {
	protocolFault, _ := transferfault.NewSession(transferfault.ScopeSessionTerminal, transferfault.SessionProtocol)
	for _, rejected := range []error{
		ErrReceiverAuthentication, relayv2.ErrProtocol,
		protocolsession.ErrServerHelloSignature, protocolsession.ErrServerHelloMalformed,
		transferfault.Wrap(protocolFault, protocolsession.ErrUnsupportedVersion),
		transferfault.Wrap(protocolFault, protocolsession.ErrKeyAgreement),
		&relayv2.RelayError{Code: v2.ErrorStopped}, &relayv2.RelayError{Code: v2.ErrorInvalidProof},
	} {
		t.Run(rejected.Error(), func(t *testing.T) {
			clock := &receiverFakeClock{now: time.Unix(1, 0)}
			var terminalCount atomic.Int32
			recovery, _ := NewReceiverRecovery(ReceiverRecoveryOptions{Clock: clock, Observe: func(value ReceiverRecoveryObservation) {
				if value.Phase == ReceiverRecoveryTerminal && errors.Is(value.Err, rejected) {
					terminalCount.Add(1)
				}
			}})
			config := receiverUnavailableConfig("one")
			config.Dial = func(context.Context, relayv2.ReceiverConfig) (ReceiverConnection, error) {
				return nil, rejected
			}
			set, err := recovery.Replace(context.Background(), config)
			if set != nil || !errors.Is(err, rejected) || len(clock.waits) != 0 || terminalCount.Load() != 1 {
				t.Fatal(set, err, clock.waits, terminalCount.Load())
			}
		})
	}
}

func TestReceiverRecoveryRequiresStopsFromEveryResolvedRoute(t *testing.T) {
	const known = "https://known.example"
	const alternate = "https://alternate.example"
	unresolved := errors.New("one relay alias is unresolved")
	for _, test := range []struct {
		name       string
		additional []string
		resolveErr error
		alternate  v2.ErrorCode
		wantStop   bool
	}{
		{name: "every advertised route stopped", additional: []string{alternate}, alternate: v2.ErrorStopped, wantStop: true},
		{name: "another route timed out", additional: []string{alternate}, alternate: v2.ErrorNotFound},
		{name: "another route refused proof", additional: []string{alternate}, alternate: v2.ErrorInvalidProof},
		{name: "incomplete discovery", additional: []string{alternate}, alternate: v2.ErrorStopped, resolveErr: unresolved},
	} {
		t.Run(test.name, func(t *testing.T) {
			clock := &receiverFakeClock{now: time.Unix(1, 0)}
			recovery, err := NewReceiverRecovery(ReceiverRecoveryOptions{
				Clock: clock, WaitTimeout: time.Second,
				Jitter: func(delay time.Duration) time.Duration { return delay },
			})
			if err != nil {
				t.Fatal(err)
			}
			var resolutions, alternateDials atomic.Int32
			config := receiverUnavailableConfig(known)
			config.Discovery = testCandidateDiscovery(func(context.Context) ([]string, error) {
				resolutions.Add(1)
				return test.additional, test.resolveErr
			})
			config.Dial = func(_ context.Context, dial relayv2.ReceiverConfig) (ReceiverConnection, error) {
				if dial.RelayBaseURL == alternate {
					alternateDials.Add(1)
					return nil, &relayv2.RelayError{Code: test.alternate}
				}
				return nil, &relayv2.RelayError{Code: v2.ErrorStopped}
			}
			set, err := recovery.Join(t.Context(), config)
			if set != nil || err == nil || errors.Is(err, ErrReceiverShareStopped) != test.wantStop {
				t.Fatalf("set=%v err=%v, confirmed stop=%t", set, err, test.wantStop)
			}
			if resolutions.Load() != 1 || alternateDials.Load() == 0 {
				t.Fatalf("resolutions=%d alternate dials=%d", resolutions.Load(), alternateDials.Load())
			}
			if test.alternate == v2.ErrorNotFound && alternateDials.Load() < 2 {
				t.Fatal("temporarily unavailable alternate lost its retry")
			}
		})
	}
}

func TestReceiverRecoveryAttemptDeadlineAndCancellationJoin(t *testing.T) {
	attemptDeadline := make(chan context.CancelFunc, 1)
	dialEntered := make(chan struct{})
	finished := make(chan struct{})
	clock := &receiverBlockedRetryClock{waiting: make(chan struct{})}
	recovery, _ := NewReceiverRecovery(ReceiverRecoveryOptions{
		Clock: clock,
		TimeoutContext: func(ctx context.Context, duration time.Duration) (context.Context, context.CancelFunc) {
			if duration != receiverAttemptTimeout {
				t.Errorf("attempt duration=%s", duration)
			}
			child, cancel := context.WithCancel(ctx)
			attemptDeadline <- cancel
			return child, cancel
		},
	})
	config := receiverUnavailableConfig("one")
	config.Dial = func(ctx context.Context, _ relayv2.ReceiverConfig) (ReceiverConnection, error) {
		defer close(finished)
		close(dialEntered)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan error, 1)
	go func() { _, err := recovery.Replace(ctx, config); result <- err }()
	expireAttempt := <-attemptDeadline
	// Context creation does not establish dial ownership: an attempt that
	// expires before Dial starts correctly skips it entirely.
	<-dialEntered
	expireAttempt()
	<-clock.waiting
	if ctx.Err() != nil {
		t.Fatal("attempt expiry canceled the caller", ctx.Err())
	}
	cancel()
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	select {
	case <-finished:
	default:
		t.Fatal("returned before dial released its ownership")
	}
}

type receiverBlockedRetryClock struct{ waiting chan struct{} }

func (*receiverBlockedRetryClock) Now() time.Time { return time.Unix(1, 0) }
func (clock *receiverBlockedRetryClock) Wait(ctx context.Context, _ time.Duration, _ <-chan struct{}) error {
	close(clock.waiting)
	<-ctx.Done()
	return ctx.Err()
}

func TestReceiverRecoveryWaitingDeadlineClosesActiveAttempt(t *testing.T) {
	const waitLimit = time.Minute
	window := make(chan context.CancelFunc, 1)
	entered := make(chan struct{})
	finished := make(chan struct{})
	recovery, _ := NewReceiverRecovery(ReceiverRecoveryOptions{
		WaitTimeout: waitLimit,
		TimeoutContext: func(ctx context.Context, duration time.Duration) (context.Context, context.CancelFunc) {
			child, cancel := context.WithCancel(ctx)
			if duration == waitLimit {
				window <- cancel
			} else if duration != receiverAttemptTimeout {
				t.Errorf("unexpected deadline=%s", duration)
			}
			return child, cancel
		},
	})
	config := receiverUnavailableConfig("one")
	config.Dial = func(ctx context.Context, _ relayv2.ReceiverConfig) (ReceiverConnection, error) {
		close(entered)
		<-ctx.Done()
		close(finished)
		return nil, ctx.Err()
	}
	ctx := t.Context()
	result := make(chan error, 1)
	go func() { _, err := recovery.Replace(ctx, config); result <- err }()
	expireWindow := <-window
	<-entered
	expireWindow()
	if err := <-result; !errors.Is(err, ErrReceiverWaitExpired) {
		t.Fatal(err)
	}
	if ctx.Err() != nil {
		t.Fatal("waiting deadline canceled caller", ctx.Err())
	}
	select {
	case <-finished:
	default:
		t.Fatal("waiting deadline returned before dial released ownership")
	}
}

func TestReceiverRecoveryRejectsInvalidEndpointSets(t *testing.T) {
	recovery, _ := NewReceiverRecovery(ReceiverRecoveryOptions{})
	for _, endpoints := range [][]string{nil, {"one", "one"}, make([]string, MaximumEndpoints+1)} {
		for _, open := range []func(context.Context, ReceiverConfig) (*Receiver, error){recovery.Join, recovery.Replace} {
			if set, err := open(context.Background(), receiverUnavailableConfig(endpoints...)); set != nil || err == nil || err.Error() == "" {
				t.Fatal(set, err)
			}
		}
	}
	if (&ReceiverJoinFailure{}).Error() == "" {
		t.Fatal("empty failure lacks diagnostic")
	}
}

func TestReceiverInitialPublicationRejectsConcurrentIdentityChange(t *testing.T) {
	recovery, _ := NewReceiverRecovery(ReceiverRecoveryOptions{})
	receiver := &Receiver{ctx: context.Background(), config: ReceiverConfig{recovery: recovery}, ready: make(chan struct{})}
	if err := recovery.validateDescriptor([]byte{1}); err != nil {
		t.Fatal(err)
	}
	// The candidate completed authentication before the competing descriptor
	// arrived. Publication must still consult the share's current authority.
	candidate := &receiversession.Runtime{}
	if err := recovery.validateDescriptor([]byte{2}); !errors.Is(err, ErrReceiverShareChanged) {
		t.Fatal(err)
	}
	var lane admittedLane
	if err := receiver.publishInitial(context.Background(), candidate, nil, nil, &lane); !errors.Is(err, ErrReceiverShareChanged) || receiver.current() != nil {
		t.Fatal(err)
	}
	select {
	case <-receiver.ready:
		t.Fatal("contradictory identity published as ready")
	default:
	}
}

func TestReceiverRecoveryDescriptorAndDelayBounds(t *testing.T) {
	clock := &receiverFakeClock{now: time.Unix(1, 0)}
	recovery, _ := NewReceiverRecovery(ReceiverRecoveryOptions{Clock: clock, Jitter: func(time.Duration) time.Duration { return -1 }})
	if err := recovery.validateDescriptor([]byte{1, 2}); err != nil {
		t.Fatal(err)
	}
	if err := recovery.validateDescriptor([]byte{1, 2}); err != nil {
		t.Fatal(err)
	}
	if err := recovery.validateDescriptor([]byte{1, 3}); !errors.Is(err, ErrReceiverShareChanged) {
		t.Fatal(err)
	}
	if _, err := recovery.endpoints([]string{"one"}); !errors.Is(err, ErrReceiverShareChanged) {
		t.Fatal(err)
	}
	if err := recovery.validateDescriptor([]byte{1, 2}); !errors.Is(err, ErrReceiverShareChanged) {
		t.Fatal("identity failure was reversible")
	}
	started := clock.Now()
	pace := recovery.retryPace(started, 0)
	if pace.delay != receiverRetryDelay/2 || pace.phase != ReceiverRecoveryRetrying {
		t.Fatal(pace)
	}
	clock.Wait(context.Background(), time.Hour, nil)
	err := &relayv2.RelayError{Code: v2.ErrorAdmission, RetryAfter: time.Hour}
	recovery.recordFailure("one", err)
	pace = recovery.retryPace(started, 100)
	delay := recovery.scheduleEndpointRetry("one", pace, nil)
	if delay != receiverMaximumRetryDelay || pace.phase != ReceiverRecoveryWaiting {
		t.Fatal(delay, pace)
	}
	for _, options := range []ReceiverRecoveryOptions{{InitialWait: -1}, {FastWindow: -1}, {WaitTimeout: -1}} {
		if _, err := NewReceiverRecovery(options); err == nil {
			t.Fatal("negative duration accepted")
		}
	}
}

func TestReceiverRecoveryRejectsInvalidCallerLifetimes(t *testing.T) {
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	for _, test := range []struct {
		name  string
		ctx   context.Context
		cause error
	}{
		{name: "missing"},
		{name: "canceled", ctx: canceled, cause: context.Canceled},
	} {
		t.Run(test.name, func(t *testing.T) {
			recovery, _ := NewReceiverRecovery(ReceiverRecoveryOptions{})
			config := receiverUnavailableConfig("one")
			config.Dial = func(context.Context, relayv2.ReceiverConfig) (ReceiverConnection, error) {
				t.Error("invalid caller lifetime reached dial")
				return nil, relayv2.ErrProtocol
			}
			for _, open := range []func(context.Context, ReceiverConfig) (*Receiver, error){recovery.Join, recovery.Replace} {
				set, err := open(test.ctx, config)
				if set != nil || err == nil || (test.cause != nil && !errors.Is(err, test.cause)) {
					t.Fatal(set, err)
				}
			}
		})
	}
}

func TestReceiverHardDeadlineOnlyBindsItsEndpointAcrossJoins(t *testing.T) {
	synctest.Test(t, runReceiverHardDeadlineOnlyBindsItsEndpointAcrossJoins)
}

func runReceiverHardDeadlineOnlyBindsItsEndpointAcrossJoins(t *testing.T) {
	clock := SystemClock{}
	recovery, err := NewReceiverRecovery(ReceiverRecoveryOptions{
		Clock: clock, Jitter: func(time.Duration) time.Duration { return 0 },
	})
	if err != nil {
		t.Fatal(err)
	}
	const blocked = "busy"
	var busy, healthy atomic.Int32
	config := receiverUnavailableConfig(blocked, "restarting")
	config.Dial = func(_ context.Context, request relayv2.ReceiverConfig) (ReceiverConnection, error) {
		if request.RelayBaseURL == blocked {
			busy.Add(1)
			return nil, &relayv2.WebSocketDialError{StatusCode: 503, RetryAfter: 30 * time.Second}
		}
		healthy.Add(1)
		return nil, &relayv2.RelayError{Code: v2.ErrorStarting}
	}
	start := clock.Now()
	if _, err = recovery.Join(t.Context(), config); !errors.Is(err, ErrReceiverUnavailable) ||
		clock.Now().Sub(start) != ReceiverInitialWait || busy.Load() != 1 || healthy.Load() < 2 {
		t.Fatalf("join=%v elapsed=%s dials=(%d,%d)", err, clock.Now().Sub(start), busy.Load(), healthy.Load())
	}
	// A replacement on the blocked route waits out the original deadline even
	// with minimum jitter, then receives a terminal answer on the next dial.
	config.Receiver.Capability.Relays = []string{blocked}
	config.Dial = func(context.Context, relayv2.ReceiverConfig) (ReceiverConnection, error) {
		busy.Add(1)
		return nil, &relayv2.RelayError{Code: v2.ErrorStopped}
	}
	if _, err = recovery.Replace(t.Context(), config); !errors.Is(err, ErrReceiverShareStopped) ||
		clock.Now().Sub(start) != 30*time.Second || busy.Load() != 2 {
		t.Fatalf("replacement=%v elapsed=%s dials=%d", err, clock.Now().Sub(start), busy.Load())
	}
}

func TestReceiverRecoveryRequiresInitialDescriptorAuthFromEveryResolvedRoute(t *testing.T) {
	const known = "https://known.example"
	const alternate = "https://alternate.example"
	unresolved := errors.New("one relay alias is unresolved")
	descriptorAuthErr := errors.Join(ErrReceiverAuthentication, liveshare.ErrDescriptorAuthentication)
	for _, test := range []struct {
		name              string
		additional        []string
		resolveErr        error
		alternateFailures []error
		authenticated     bool
		rejoin            bool
		replace           bool
		wantAggregate     bool
	}{
		{name: "single route fails initial descriptor auth", wantAggregate: true},
		{name: "every resolved route fails initial descriptor auth", additional: []string{alternate}, alternateFailures: []error{descriptorAuthErr}, wantAggregate: true},
		{name: "transient alternate later fails descriptor auth", additional: []string{alternate}, alternateFailures: []error{&relayv2.RelayError{Code: v2.ErrorNotFound}, descriptorAuthErr}, wantAggregate: true},
		{name: "another route stays unavailable", additional: []string{alternate}, alternateFailures: []error{&relayv2.RelayError{Code: v2.ErrorNotFound}}},
		{name: "another route denies access", additional: []string{alternate}, alternateFailures: []error{&relayv2.RelayError{Code: v2.ErrorAccessDenied}}},
		{name: "another route is stopped", additional: []string{alternate}, alternateFailures: []error{&relayv2.RelayError{Code: v2.ErrorStopped}}},
		{name: "another route has non-auth malformed descriptor", additional: []string{alternate}, alternateFailures: []error{ErrReceiverAuthentication}},
		{name: "incomplete alias discovery", additional: []string{alternate}, resolveErr: unresolved, alternateFailures: []error{descriptorAuthErr}},
		{name: "already authenticated recovery never reports initial mismatch", authenticated: true},
		{name: "rejoin for proven operation never reports initial mismatch", rejoin: true},
		{name: "session replacement never reports initial mismatch", replace: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			clock := &receiverFakeClock{now: time.Unix(1, 0)}
			recovery, err := NewReceiverRecovery(ReceiverRecoveryOptions{
				Clock: clock, WaitTimeout: time.Second,
				Jitter: func(delay time.Duration) time.Duration { return delay },
			})
			if err != nil {
				t.Fatal(err)
			}
			if test.authenticated {
				if err := recovery.validateDescriptor([]byte("authenticated-descriptor")); err != nil {
					t.Fatal(err)
				}
			}
			var alternateDials atomic.Int32
			config := receiverUnavailableConfig(known)
			if len(test.additional) != 0 || test.resolveErr != nil {
				config.Discovery = testCandidateDiscovery(func(context.Context) ([]string, error) {
					return test.additional, test.resolveErr
				})
			}
			config.Dial = func(_ context.Context, dial relayv2.ReceiverConfig) (ReceiverConnection, error) {
				if dial.RelayBaseURL == alternate {
					index := int(alternateDials.Add(1)) - 1
					if index >= len(test.alternateFailures) {
						index = len(test.alternateFailures) - 1
					}
					return nil, test.alternateFailures[index]
				}
				return nil, descriptorAuthErr
			}
			var set *Receiver
			switch {
			case test.replace:
				set, err = recovery.Replace(t.Context(), config)
			case test.rejoin:
				set, err = recovery.Rejoin(t.Context(), config)
			default:
				set, err = recovery.Join(t.Context(), config)
			}
			if set != nil || err == nil || errors.Is(err, ErrReceiverDescriptorAuthentication) != test.wantAggregate {
				t.Fatalf("set=%v err=%v, want ErrReceiverDescriptorAuthentication=%t", set, err, test.wantAggregate)
			}
		})
	}
}

type capturingHelloChannel struct {
	*memoryPipeEnd
	mu         sync.Mutex
	firstFrame []byte
}

func (c *capturingHelloChannel) Send(ctx context.Context, frame framechannel.Frame) error {
	c.mu.Lock()
	if c.firstFrame == nil {
		c.firstFrame = bytes.Clone(frame)
	}
	c.mu.Unlock()
	return c.memoryPipeEnd.Send(ctx, frame)
}

func (c *capturingHelloChannel) clientHello() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return bytes.Clone(c.firstFrame)
}

func TestReceiverRecoveryJoinRequestsPreloadAndReplaceOmitsPreload(t *testing.T) {
	const relayURL = "http://127.0.0.1:18099"
	sender, factory := newInMemoryLiveSender(t, relayURL)
	endpoint, err := v2.NormalizeRelayEndpoint(relayURL)
	if err != nil {
		t.Fatal(err)
	}
	recovery, err := NewReceiverRecovery(ReceiverRecoveryOptions{
		Jitter: func(delay time.Duration) time.Duration { return delay },
	})
	if err != nil {
		t.Fatal(err)
	}

	var senderDone sync.WaitGroup
	var mu sync.Mutex
	var captured []*capturingHelloChannel
	// Leave RootPreloadPolicy at its zero value (RootPreloadRequest) so this
	// verifies Join requests root preload by default without explicit opt-in.
	cfg := ReceiverConfig{
		Receiver: liveshare.ReceiverConfig{
			Capacity:   testReceiveCapacity(t),
			Capability: sender.Capability(),
		},
		Dial: func(context.Context, relayv2.ReceiverConfig) (ReceiverConnection, error) {
			senderEnd, receiverEnd := newMemoryPipe()
			ch := &capturingHelloChannel{memoryPipeEnd: receiverEnd}
			mu.Lock()
			captured = append(captured, ch)
			mu.Unlock()
			senderDone.Go(func() {
				admission, admitErr := factory.AdmitChannel(context.Background(), senderEnd)
				if admitErr != nil {
					_ = senderEnd.Close()
					return
				}
				if admission.Session != nil {
					<-admission.Session.Done()
					admission.Session.Close()
				}
			})
			return &customChannelReceiverConnection{
				stagedCloseReceiverConnection: &stagedCloseReceiverConnection{
					descriptor: sender.Registration().Descriptor,
					channel:    receiverEnd,
					endpoint:   endpoint,
					done:       make(chan struct{}),
				},
				customChannel: ch,
			}, nil
		},
	}

	initialSet, err := recovery.Join(t.Context(), cfg)
	if err != nil {
		t.Fatalf("Join: %v", err)
	}
	initialRT, _, err := initialSet.WaitReady(t.Context())
	if err != nil {
		initialSet.Close()
		t.Fatalf("Join WaitReady: %v", err)
	}
	if _, ok := initialRT.PreloadedRootPage(); !ok {
		initialSet.Close()
		t.Fatal("Join runtime did not receive handshake-preloaded root page")
	}
	initialSet.Close()

	// Replace with the same config (defaulting to RootPreloadRequest) must
	// clear the flag on the wire so reconnects stay header-only.
	replacedSet, err := recovery.Replace(t.Context(), cfg)
	if err != nil {
		t.Fatalf("Replace: %v", err)
	}
	replacedRT, _, err := replacedSet.WaitReady(t.Context())
	if err != nil {
		replacedSet.Close()
		t.Fatalf("Replace WaitReady: %v", err)
	}
	if _, ok := replacedRT.PreloadedRootPage(); ok {
		replacedSet.Close()
		t.Fatal("Replace runtime unexpectedly received handshake-preloaded root page")
	}
	replacedSet.Close()
	senderDone.Wait()

	mu.Lock()
	defer mu.Unlock()
	if len(captured) != 2 {
		t.Fatalf("captured handshakes = %d, want 2", len(captured))
	}
	joinHello := captured[0].clientHello()
	replaceHello := captured[1].clientHello()
	if len(joinHello) != protocolsession.ClientHelloSize ||
		joinHello[5] != byte(protocolsession.ClientHelloFlagRequestRootPreload) {
		t.Fatalf("Join ClientHello len=%d flags=%#x, want len=%d flags=%#x",
			len(joinHello), joinHello[5], protocolsession.ClientHelloSize, protocolsession.ClientHelloFlagRequestRootPreload)
	}
	if len(replaceHello) != protocolsession.ClientHelloSize || replaceHello[5] != 0 {
		t.Fatalf("Replace ClientHello len=%d flags=%#x, want len=%d flags=0",
			len(replaceHello), replaceHello[5], protocolsession.ClientHelloSize)
	}
}

func TestReceiverEntrypointsRejectInvalidRootPreloadPolicyBeforeDial(t *testing.T) {
	recovery, err := NewReceiverRecovery(ReceiverRecoveryOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		open func(context.Context, ReceiverConfig) (*Receiver, error)
	}{
		{name: "NewReceiver", open: NewReceiver},
		{name: "Join", open: recovery.Join},
		{name: "Rejoin", open: recovery.Rejoin},
		{name: "Replace", open: recovery.Replace},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var dials atomic.Int32
			cfg := receiverUnavailableConfig("https://relay.example")
			cfg.Receiver.RootPreloadPolicy = receiversession.RootPreloadPolicy(99)
			cfg.Dial = func(context.Context, relayv2.ReceiverConfig) (ReceiverConnection, error) {
				dials.Add(1)
				return nil, errors.New("unexpected dial")
			}
			set, err := tc.open(t.Context(), cfg)
			if set != nil || !errors.Is(err, session.ErrRuntimeConfig) || dials.Load() != 0 {
				t.Fatalf("%s(invalid policy) = (set=%v, err=%v, dials=%d), want (nil, %v, 0)",
					tc.name, set, err, dials.Load(), session.ErrRuntimeConfig)
			}
		})
	}
}
