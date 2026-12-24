package relayset

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	v2 "github.com/windshare/windshare/relay/protocol/v2"
	"github.com/windshare/windshare/transport/relayv2"
)

func TestSenderLifecycleChecksOwnerBeforeDialAndLateInstall(t *testing.T) {
	for _, allowDial := range []bool{false, true} {
		recovered := &senderRelayTestEndpoint{}
		dialer := &senderRelayTestDialer{dial: func(context.Context, relayv2.SenderConfig) (SenderConnection, error) {
			return NewSenderConnection(recovered), nil
		}}
		config := newSenderRelayTestConfig(t, nil, dialer, newSenderRelayTestClock())
		config.AllowRecovery = func() bool { calls, _ := dialer.Snapshot(); return allowDial && len(calls) == 0 }
		lifecycle, err := NewSenderLifecycle(config)
		if err != nil {
			t.Fatal(err)
		}
		if err := lifecycle.recover(t.Context()); !errors.Is(err, ErrStopped) {
			t.Fatalf("recovery = %v", err)
		}
		calls, _ := dialer.Snapshot()
		if (len(calls) == 1) != allowDial || int(recovered.closeCalls.Load()) != len(calls) || lifecycle.generation != 0 {
			t.Fatalf("allow dial %v, dials %d, closed %d, generation %d", allowDial, len(calls), recovered.closeCalls.Load(), lifecycle.generation)
		}
	}
}

func TestSenderRelayRecoveryRetriesUnexpectedDisconnectWithBackoff(t *testing.T) {
	disconnect := errors.New("unexpected relay disconnect")
	transient := errors.New("relay temporarily unavailable")
	accepted := new(relayv2.Channel)
	initial := &senderRelayTestEndpoint{
		accept: func(context.Context) (*relayv2.Channel, error) {
			return nil, disconnect
		},
	}
	recovered := &senderRelayTestEndpoint{
		accept: func(context.Context) (*relayv2.Channel, error) {
			return accepted, nil
		},
	}
	clock := newSenderRelayTestClock()
	var attempts atomic.Int32
	dialer := &senderRelayTestDialer{
		dial: func(context.Context, relayv2.SenderConfig) (SenderConnection, error) {
			if attempts.Add(1) == 1 {
				return SenderConnection{}, transient
			}
			return NewSenderConnection(recovered), nil
		},
	}
	lifecycle := newSenderRelayTestLifecycle(t, initial, dialer, clock)

	channel, err := lifecycle.Accept(context.Background())
	if err != nil {
		t.Fatalf("Accept after transient disconnect: %v", err)
	}
	if channel != accepted {
		t.Fatal("Accept did not use the recovered relay connection")
	}
	if got := initial.closeCalls.Load(); got != 1 {
		t.Fatalf("failed connection close calls = %d, want 1", got)
	}
	if got := recovered.closeCalls.Load(); got != 0 {
		t.Fatalf("recovered connection close calls = %d, want 0", got)
	}
	if got := clock.Waits(); len(got) != 1 || got[0] != senderRelayRetryInitial {
		t.Fatalf("recovery waits = %v, want [%v]", got, senderRelayRetryInitial)
	}

	configs, deadlines := dialer.Snapshot()
	if len(configs) != 2 || attempts.Load() != 2 {
		t.Fatalf("resume dial attempts = %d, want 2", len(configs))
	}
	for index, config := range configs {
		if config.Init != lifecycle.resume {
			t.Fatalf("dial %d did not use the authenticated resume init", index)
		}
		if config.ResumeToken != lifecycle.config.ResumeToken {
			t.Fatalf("dial %d did not use the resume token", index)
		}
		if len(config.Descriptor) != 0 {
			t.Fatalf("dial %d sent a descriptor during resume", index)
		}
		if deadlines[index].IsZero() {
			t.Fatalf("dial %d had no absolute recovery deadline", index)
		}
	}
	for _, deadline := range deadlines {
		if time.Until(deadline) > senderRelayAttemptTimeout {
			t.Fatalf("unbounded attempt deadline=%v", deadline)
		}
	}
}

func TestSenderRelayRecoveryReusesLifecycleStreamPolicyAndPublishesTypedAttempts(t *testing.T) {
	initial := &senderRelayTestEndpoint{
		accept: func(context.Context) (*relayv2.Channel, error) {
			return nil, errors.New("disconnect provider canary")
		},
	}
	recovered := &senderRelayTestEndpoint{
		accept: func(context.Context) (*relayv2.Channel, error) {
			return new(relayv2.Channel), nil
		},
	}
	var dialCount int
	dialer := &senderRelayTestDialer{
		dial: func(context.Context, relayv2.SenderConfig) (SenderConnection, error) {
			dialCount++
			if dialCount == 1 {
				return SenderConnection{}, errors.New("transient provider canary")
			}
			return NewSenderConnection(recovered), nil
		},
	}
	lifecycle := newSenderRelayTestLifecycle(t, initial, dialer, newSenderRelayTestClock())
	lifecycle.config.LifecycleObservationCapacity = relayv2.DefaultLifecycleObservationCapacity
	var attempts []Attempt
	lifecycle.config.ObserveAttempt = func(value Attempt) {
		attempts = append(attempts, value)
	}
	if _, err := lifecycle.Accept(context.Background()); err != nil {
		t.Fatal(err)
	}
	configs, _ := dialer.Snapshot()
	for index, config := range configs {
		if config.Dial.LifecycleObservationCapacity != relayv2.DefaultLifecycleObservationCapacity {
			t.Fatalf("recovery dial %d lost the lifecycle stream policy", index)
		}
	}
	if len(attempts) != 4 ||
		attempts[0].Number != 1 || attempts[0].State != AttemptStarted ||
		attempts[1].Number != 1 || attempts[1].State != AttemptFailed ||
		attempts[2].Number != 2 || attempts[2].State != AttemptStarted ||
		attempts[3].Number != 2 || attempts[3].State != AttemptSucceeded {
		t.Fatalf("recovery attempt events = %#v", attempts)
	}
	for _, attempt := range attempts {
		if attempt.State != AttemptFailed && attempt.Failure != nil {
			t.Fatalf("successful recovery retained provider failure: %#v", attempts)
		}
	}
}

func TestSenderRelayRecoveryContinuesAfterFastBudget(t *testing.T) {
	clock := newSenderRelayTestClock()
	initial := &senderRelayTestEndpoint{accept: func(context.Context) (*relayv2.Channel, error) { return nil, relayv2.ErrClosed }}
	accepted := new(relayv2.Channel)
	recovered := &senderRelayTestEndpoint{accept: func(context.Context) (*relayv2.Channel, error) { return accepted, nil }}
	start := clock.Now()
	dialer := &senderRelayTestDialer{dial: func(context.Context, relayv2.SenderConfig) (SenderConnection, error) {
		if clock.Now().Sub(start) > 2*time.Minute {
			return NewSenderConnection(recovered), nil
		}
		return SenderConnection{}, errors.New("temporary outage")
	}}
	lifecycle := newSenderRelayTestLifecycle(t, initial, dialer, clock)
	lifecycle.config.Jitter = func(delay time.Duration) time.Duration { return delay }
	waiting := 0
	lifecycle.config.ObserveAttempt = func(event Attempt) {
		if event.State == AttemptWaiting {
			waiting++
		}
	}
	channel, err := lifecycle.Accept(t.Context())
	if err != nil || channel != accepted {
		t.Fatalf("recovery=(%v,%v)", channel, err)
	}
	waits := clock.Waits()
	if waiting != 1 || waits[len(waits)-1] != senderRelaySlowRetry || clock.Now().Sub(start) <= senderRelayRecoveryWindow {
		t.Fatalf("waiting=%d waits=%v", waiting, waits)
	}
	if initial.closeCalls.Load() != 1 {
		t.Fatal("old connection was not retired exactly once")
	}
}

func TestSenderRelayAcceptCancellationClosesLateDialSuccess(t *testing.T) {
	disconnect := errors.New("unexpected relay disconnect")
	initial := &senderRelayTestEndpoint{
		accept: func(context.Context) (*relayv2.Channel, error) {
			return nil, disconnect
		},
	}
	late := &senderRelayTestEndpoint{
		accept: func(context.Context) (*relayv2.Channel, error) {
			return nil, errors.New("caller-canceled relay connection was installed")
		},
	}
	dialStarted := make(chan struct{})
	dialer := &senderRelayTestDialer{
		dial: func(ctx context.Context, _ relayv2.SenderConfig) (SenderConnection, error) {
			close(dialStarted)
			// A completed handshake may surface at the same instant its context
			// is canceled, so recovery must close the result before installation.
			<-ctx.Done()
			return NewSenderConnection(late), nil
		},
	}
	lifecycle := newSenderRelayTestLifecycle(t, initial, dialer, newSenderRelayTestClock())
	acceptContext, cancelAccept := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() {
		_, err := lifecycle.Accept(acceptContext)
		result <- err
	}()

	senderRelayAwaitSignal(t, dialStarted, "caller-bound resume dial")
	cancelAccept()
	err := senderRelayAwaitError(t, result)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Accept error = %v, want caller cancellation", err)
	}
	if got := initial.closeCalls.Load(); got != 1 {
		t.Fatalf("failed connection close calls = %d, want 1", got)
	}
	if got := late.closeCalls.Load(); got != 1 {
		t.Fatalf("caller-canceled late connection close calls = %d, want 1", got)
	}
	if got := late.acceptCalls.Load(); got != 0 {
		t.Fatalf("caller-canceled late connection Accept calls = %d, want 0", got)
	}
	lifecycle.mu.Lock()
	installed := lifecycle.connection.valid()
	stopping := lifecycle.stopping
	lifecycle.mu.Unlock()
	if installed || stopping {
		t.Fatalf("caller cancellation state: installed=%v stopping=%v", installed, stopping)
	}
}

func TestSenderRelayStopRecoveryInterruptsBackoffWithoutResume(t *testing.T) {
	disconnect := errors.New("unexpected relay disconnect")
	transient := errors.New("relay temporarily unavailable")
	initial := &senderRelayTestEndpoint{
		accept: func(context.Context) (*relayv2.Channel, error) {
			return nil, disconnect
		},
	}
	waiting := make(chan struct{})
	clock := newSenderRelayTestClock()
	clock.wait = func(ctx context.Context, _ time.Duration, _ <-chan struct{}) error {
		close(waiting)
		<-ctx.Done()
		return ctx.Err()
	}
	dialer := &senderRelayTestDialer{
		dial: func(context.Context, relayv2.SenderConfig) (SenderConnection, error) {
			return SenderConnection{}, transient
		},
	}
	lifecycle := newSenderRelayTestLifecycle(t, initial, dialer, clock)
	result := make(chan error, 1)
	go func() {
		_, err := lifecycle.Accept(context.Background())
		result <- err
	}()

	senderRelayAwaitSignal(t, waiting, "recovery backoff")
	lifecycle.StopRecovery()
	err := senderRelayAwaitError(t, result)
	if !errors.Is(err, ErrStopped) {
		t.Fatalf("Accept error = %v, want explicit recovery stop", err)
	}
	configs, _ := dialer.Snapshot()
	if len(configs) != 1 {
		t.Fatalf("resume dial attempts after stop = %d, want 1", len(configs))
	}
	if got := initial.closeCalls.Load(); got != 1 {
		t.Fatalf("failed connection close calls = %d, want 1", got)
	}
}

func TestSenderRelayStopWinsDialSuccessAndClosesLateConnection(t *testing.T) {
	disconnect := errors.New("unexpected relay disconnect")
	initial := &senderRelayTestEndpoint{
		accept: func(context.Context) (*relayv2.Channel, error) {
			return nil, disconnect
		},
	}
	late := &senderRelayTestEndpoint{
		closeErr: errors.New("late transport release failed"),
		accept: func(context.Context) (*relayv2.Channel, error) {
			return nil, errors.New("late relay connection was installed")
		},
	}
	dialStarted := make(chan struct{})
	releaseDial := make(chan struct{})
	dialer := &senderRelayTestDialer{
		dial: func(context.Context, relayv2.SenderConfig) (SenderConnection, error) {
			close(dialStarted)
			// A transport can finish its handshake just after cancellation; the
			// lifecycle must arbitrate installation rather than trust the dial.
			<-releaseDial
			return NewSenderConnection(late), nil
		},
	}
	lifecycle := newSenderRelayTestLifecycle(t, initial, dialer, newSenderRelayTestClock())
	result := make(chan error, 1)
	go func() {
		_, err := lifecycle.Accept(context.Background())
		result <- err
	}()

	senderRelayAwaitSignal(t, dialStarted, "resume dial")
	lifecycle.StopRecovery()
	close(releaseDial)
	err := senderRelayAwaitError(t, result)
	if !errors.Is(err, ErrStopped) {
		t.Fatalf("Accept error = %v, want explicit recovery stop", err)
	}
	if got := late.closeCalls.Load(); got != 1 {
		t.Fatalf("late connection close calls = %d, want 1", got)
	}
	if got := late.acceptCalls.Load(); got != 0 {
		t.Fatalf("late connection Accept calls = %d, want 0", got)
	}
	if got := initial.closeCalls.Load(); got != 1 {
		t.Fatalf("failed connection close calls = %d, want 1", got)
	}
	lifecycle.mu.Lock()
	installed := lifecycle.connection.valid()
	lifecycle.mu.Unlock()
	if installed {
		t.Fatal("late relay connection was installed after explicit stop")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	cleanupErr := lifecycle.Cleanup(ctx)
	if release, ok := errors.AsType[*ConnectionCloseError](cleanupErr); !ok || !errors.Is(release, late.closeErr) {
		t.Fatalf("cleanup lost the late connection failure: %v", cleanupErr)
	}
}

func TestSenderRelayDefaultRecoveryDependenciesHonorContext(t *testing.T) {
	clock := SystemClock{}
	before := time.Now()
	now := clock.Now()
	after := time.Now()
	if now.Before(before) || now.After(after) {
		t.Fatalf("wall recovery time = %v, outside [%v, %v]", now, before, after)
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := clock.Wait(canceled, time.Hour, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled wall recovery wait = %v", err)
	}
	connection, err := (relayV2SenderDialer{}).Dial(context.Background(), relayv2.SenderConfig{})
	if err == nil || connection.valid() {
		t.Fatalf("invalid default dial = (%v, %v)", connection.valid(), err)
	}
	if err := connection.Close(); err != nil {
		t.Fatalf("close empty connection: %v", err)
	}
}

func TestSenderRelayCleanupKeepsDefaultDependenciesAndClosesOnce(t *testing.T) {
	initial := &senderRelayTestEndpoint{
		accept: func(context.Context) (*relayv2.Channel, error) {
			return nil, errors.New("unused")
		},
	}
	lifecycle := newSenderRelayTestLifecycle(t, initial, nil, nil)
	if _, ok := lifecycle.config.Dialer.(relayV2SenderDialer); !ok {
		t.Fatalf("default dialer type = %T", lifecycle.config.Dialer)
	}
	if _, ok := lifecycle.config.Clock.(SystemClock); !ok {
		t.Fatalf("default recovery clock type = %T", lifecycle.config.Clock)
	}

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	firstErr := lifecycle.Cleanup(canceled)
	if stop, ok := errors.AsType[*RouteStopError](firstErr); !ok || !errors.Is(stop.Cause, context.Canceled) {
		t.Fatalf("Cleanup error = %v, want canceled STOP", firstErr)
	}
	if _, ok := errors.AsType[*ConnectionCloseError](firstErr); ok {
		t.Fatalf("remote failure attributed to connection close: %v", firstErr)
	}
	secondErr := lifecycle.Cleanup(context.Background())
	if !errors.Is(secondErr, context.Canceled) {
		t.Fatalf("idempotent Cleanup error = %v, want original result", secondErr)
	}
	if got := initial.closeCalls.Load(); got != 1 {
		t.Fatalf("cleanup connection close calls = %d, want 1", got)
	}
	lifecycle.mu.Lock()
	installed := lifecycle.connection.valid()
	stopping := lifecycle.stopping
	lifecycle.mu.Unlock()
	if installed || !stopping {
		t.Fatalf("cleanup lifecycle state: installed=%v stopping=%v", installed, stopping)
	}
}

func TestSenderCleanupPreservesBothRouteStopAndTransportClose(t *testing.T) {
	closeFailure := errors.New("transport release failed")
	initial := &senderRelayTestEndpoint{closeErr: closeFailure}
	lifecycle := newSenderRelayTestLifecycle(t, initial, nil, nil)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, wait := range []context.Context{ctx, t.Context()} {
		err := lifecycle.Cleanup(wait)
		stop, stopped := errors.AsType[*RouteStopError](err)
		release, closed := errors.AsType[*ConnectionCloseError](err)
		if !stopped || !closed || !errors.Is(stop, context.Canceled) || errors.Is(stop, closeFailure) ||
			!errors.Is(release, closeFailure) || errors.Is(release, context.Canceled) ||
			!errors.Is(err, closeFailure) || !errors.Is(err, context.Canceled) {
			t.Fatalf("cleanup lost failure provenance: %v", err)
		}
	}
	if initial.closeCalls.Load() != 1 {
		t.Fatal("repeated cleanup closed the transport again")
	}
}

type senderRelayTestEndpoint struct {
	accept      func(context.Context) (*relayv2.Channel, error)
	acceptCalls atomic.Int32
	closeCalls  atomic.Int32
	closeErr    error
}

func (endpoint *senderRelayTestEndpoint) Accept(ctx context.Context) (*relayv2.Channel, error) {
	endpoint.acceptCalls.Add(1)
	return endpoint.accept(ctx)
}

func (endpoint *senderRelayTestEndpoint) Close() error {
	endpoint.closeCalls.Add(1)
	return endpoint.closeErr
}

type senderRelayTestDialer struct {
	mu        sync.Mutex
	dial      func(context.Context, relayv2.SenderConfig) (SenderConnection, error)
	configs   []relayv2.SenderConfig
	deadlines []time.Time
}

func (dialer *senderRelayTestDialer) Dial(
	ctx context.Context,
	config relayv2.SenderConfig,
) (SenderConnection, error) {
	deadline, _ := ctx.Deadline()
	dialer.mu.Lock()
	dialer.configs = append(dialer.configs, config)
	dialer.deadlines = append(dialer.deadlines, deadline)
	dialer.mu.Unlock()
	return dialer.dial(ctx, config)
}

func (dialer *senderRelayTestDialer) Snapshot() ([]relayv2.SenderConfig, []time.Time) {
	dialer.mu.Lock()
	defer dialer.mu.Unlock()
	return append([]relayv2.SenderConfig(nil), dialer.configs...),
		append([]time.Time(nil), dialer.deadlines...)
}

type senderRelayTestClock struct {
	mu    sync.Mutex
	now   time.Time
	waits []time.Duration
	wait  func(context.Context, time.Duration, <-chan struct{}) error
}

func newSenderRelayTestClock() *senderRelayTestClock {
	return &senderRelayTestClock{now: time.Unix(1_700_000_000, 0)}
}

func (clock *senderRelayTestClock) Now() time.Time {
	clock.mu.Lock()
	defer clock.mu.Unlock()
	return clock.now
}

func (clock *senderRelayTestClock) Wait(ctx context.Context, delay time.Duration, wake <-chan struct{}) error {
	clock.mu.Lock()
	clock.waits = append(clock.waits, delay)
	wait := clock.wait
	if wait == nil {
		clock.now = clock.now.Add(delay)
	}
	clock.mu.Unlock()
	if wait != nil {
		return wait(ctx, delay, wake)
	}
	return ctx.Err()
}

func (clock *senderRelayTestClock) Waits() []time.Duration {
	clock.mu.Lock()
	defer clock.mu.Unlock()
	return append([]time.Duration(nil), clock.waits...)
}

func newSenderRelayTestLifecycle(
	t *testing.T,
	initial SenderTransport,
	dialer SenderDialer,
	clock Clock,
) *SenderLifecycle {
	t.Helper()
	lifecycle, err := NewSenderLifecycle(newSenderRelayTestConfig(t, initial, dialer, clock))
	if err != nil {
		t.Fatal(err)
	}
	if lifecycle.config.Initial != nil {
		t.Fatal("bootstrap relay connection remained reachable through recovery config")
	}
	return lifecycle
}

func newSenderRelayTestConfig(
	t *testing.T,
	initial SenderTransport,
	dialer SenderDialer,
	clock Clock,
) SenderLifecycleConfig {
	t.Helper()
	privateKey := ed25519.NewKeyFromSeed(senderRelayBytesFrom(0x20, ed25519.SeedSize))
	publicKey := privateKey.Public().(ed25519.PublicKey)
	pkDigest := sha256.Sum256(append([]byte("windshare/v2 sender-key\x00"), publicKey...))
	var pkHash v2.PKHash
	copy(pkHash[:], pkDigest[:v2.PKHashBytes])
	shareDigest := sha256.Sum256(append([]byte("windshare/v2 share-id\x00"), pkHash[:]...))
	var shareID v2.ShareID
	copy(shareID[:], shareDigest[:v2.ShareIDBytes])
	var shareInstance v2.ShareInstance
	copy(shareInstance[:], senderRelayBytesFrom(1, v2.ShareInstanceBytes))
	var resumeToken v2.ResumeToken
	copy(resumeToken[:], senderRelayBytesFrom(0x40, v2.ResumeTokenBytes))
	descriptor := []byte("sender relay recovery test")
	fresh, err := relayv2.NewFreshRegisterInit(
		shareID,
		shareInstance,
		pkHash,
		descriptor,
		resumeToken,
	)
	if err != nil {
		t.Fatal(err)
	}
	return SenderLifecycleConfig{
		Candidate:   Candidate{PublicURL: "https://relay.example"},
		Fresh:       fresh,
		ResumeToken: resumeToken,
		PrivateKey:  privateKey,
		Descriptor:  descriptor,
		Initial:     initial,
		Dialer:      dialer,
		Clock:       clock,
	}
}

func senderRelayBytesFrom(first byte, length int) []byte {
	result := make([]byte, length)
	for index := range result {
		result[index] = first + byte(index)
	}
	return result
}

func senderRelayAwaitSignal(t *testing.T, signal <-chan struct{}, label string) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for %s", label)
	}
}

func senderRelayAwaitError(t *testing.T, result <-chan error) error {
	t.Helper()
	select {
	case err := <-result:
		return err
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for relay recovery result")
		return nil
	}
}

func TestAttemptStateDiagnosticNames(t *testing.T) {
	for _, tc := range []struct {
		state AttemptState
		want  string
	}{
		{AttemptStarted, "started"},
		{AttemptSucceeded, "succeeded"},
		{AttemptFailed, "failed"},
		{AttemptWaiting, "waiting"},
		{AttemptParked, "parked"},
		{AttemptStage, "stage"},
		{AttemptAuthorization, "authorization"},
		{AttemptState(0), "unknown_0"},
		{AttemptState(99), "unknown_99"},
	} {
		if got := tc.state.DiagnosticName(); got != tc.want {
			t.Fatalf("AttemptState(%d).DiagnosticName() = %q, want %q", tc.state, got, tc.want)
		}
	}
}

func TestSenderLifecycleOriginForbiddenTerminalOnlyForInitialOriginRoute(t *testing.T) {
	forbidden := &relayv2.RegistrationNotSentError{Cause: &relayv2.WebSocketDialError{StatusCode: http.StatusForbidden}}

	t.Run("initial community route with Origin terminates immediately on 403", func(t *testing.T) {
		var dials atomic.Int32
		dialer := &senderRelayTestDialer{dial: func(context.Context, relayv2.SenderConfig) (SenderConnection, error) {
			dials.Add(1)
			return SenderConnection{}, forbidden
		}}
		cfg := newSenderRelayTestConfig(t, nil, dialer, newSenderRelayTestClock())
		cfg.Origin = "https://share.example"
		var sawTerminal bool
		cfg.ObserveAttempt = func(a Attempt) {
			if a.State == AttemptFailed && a.Terminal {
				sawTerminal = true
			}
		}
		lifecycle, err := NewSenderLifecycle(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if err := lifecycle.WaitReady(t.Context()); !errors.Is(err, forbidden) {
			t.Fatalf("WaitReady = %v, want forbidden error", err)
		}
		if dials.Load() != 1 || !sawTerminal {
			t.Fatalf("dials=%d sawTerminal=%v, want 1 and true", dials.Load(), sawTerminal)
		}
	})

	t.Run("route without Origin retries transient 403", func(t *testing.T) {
		var dials atomic.Int32
		recovered := &senderRelayTestEndpoint{accept: func(context.Context) (*relayv2.Channel, error) { return new(relayv2.Channel), nil }}
		dialer := &senderRelayTestDialer{dial: func(context.Context, relayv2.SenderConfig) (SenderConnection, error) {
			if dials.Add(1) == 1 {
				return SenderConnection{}, forbidden
			}
			return NewSenderConnection(recovered), nil
		}}
		cfg := newSenderRelayTestConfig(t, nil, dialer, newSenderRelayTestClock())
		lifecycle, err := NewSenderLifecycle(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if err := lifecycle.WaitReady(t.Context()); err != nil {
			t.Fatalf("WaitReady = %v, want recovery on retry", err)
		}
		if dials.Load() != 2 {
			t.Fatalf("dials = %d, want 2", dials.Load())
		}
	})

	t.Run("already-admitted route with Origin retries transient 403 during resume", func(t *testing.T) {
		var dials atomic.Int32
		initial := &senderRelayTestEndpoint{accept: func(context.Context) (*relayv2.Channel, error) { return nil, relayv2.ErrClosed }}
		accepted := new(relayv2.Channel)
		recovered := &senderRelayTestEndpoint{accept: func(context.Context) (*relayv2.Channel, error) { return accepted, nil }}
		dialer := &senderRelayTestDialer{dial: func(context.Context, relayv2.SenderConfig) (SenderConnection, error) {
			if dials.Add(1) == 1 {
				return SenderConnection{}, forbidden
			}
			return NewSenderConnection(recovered), nil
		}}
		cfg := newSenderRelayTestConfig(t, initial, dialer, newSenderRelayTestClock())
		cfg.Origin = "https://share.example"
		lifecycle, err := NewSenderLifecycle(cfg)
		if err != nil {
			t.Fatal(err)
		}
		ch, err := lifecycle.Accept(t.Context())
		if err != nil || ch != accepted || dials.Load() != 2 {
			t.Fatalf("Accept = (%v, %v) dials=%d, want recovered channel after 2 dials", ch, err, dials.Load())
		}
	})
}
