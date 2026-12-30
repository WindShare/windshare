package relayset

import (
	"context"
	"errors"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"weak"

	"github.com/windshare/windshare/transport/relayv2"
)

type retiringSenderRelayEndpoint struct {
	stream          chan relayv2.LifecycleTrace
	done            chan struct{}
	closeStarted    chan struct{}
	deferTerminal   bool
	closeOnce       sync.Once
	terminalOnce    sync.Once
	completionCalls *atomic.Int32
}

func newRetiringSenderRelayEndpoint(calls *atomic.Int32) *retiringSenderRelayEndpoint {
	return &retiringSenderRelayEndpoint{
		stream: make(chan relayv2.LifecycleTrace, 1), done: make(chan struct{}),
		closeStarted: make(chan struct{}), completionCalls: calls,
	}
}

func (*retiringSenderRelayEndpoint) Accept(context.Context) (*relayv2.Channel, error) {
	return nil, relayv2.ErrClosed
}

func (endpoint *retiringSenderRelayEndpoint) Close() error {
	endpoint.closeOnce.Do(func() {
		close(endpoint.closeStarted)
		if !endpoint.deferTerminal {
			endpoint.finish()
		}
	})
	return nil
}

func (endpoint *retiringSenderRelayEndpoint) finish() {
	endpoint.terminalOnce.Do(func() {
		endpoint.stream <- relayv2.LifecycleTrace{
			LinkID: 1, OperationID: 1, Stage: relayv2.LifecycleLinkClosed,
			RetirementSource: relayv2.LifecycleRetirementLocalClose,
			Cause:            relayv2.LifecycleCauseNone, DrainCause: relayv2.LifecycleCauseNone,
		}
		close(endpoint.stream)
		close(endpoint.done)
	})
}

func (endpoint *retiringSenderRelayEndpoint) Done() <-chan struct{} { return endpoint.done }

func (endpoint *retiringSenderRelayEndpoint) LifecycleTrace() <-chan relayv2.LifecycleTrace {
	return endpoint.stream
}

func (endpoint *retiringSenderRelayEndpoint) CompleteObservations() relayv2.LifecycleObservationCompletion {
	endpoint.completionCalls.Add(1)
	return relayv2.LifecycleObservationCompletion{
		Enqueued: 1, Loss: relayv2.LifecycleObservationLoss{CapacityDropped: 2},
	}
}

func TestSenderRelayRetirementBoundsConnectionsAndReadersAcrossRecovery(t *testing.T) {
	const recoveryCount = 64
	var completionCalls atomic.Int32
	var activeReaders atomic.Int32
	initial := newRetiringSenderRelayEndpoint(&completionCalls)
	retired := []weak.Pointer[retiringSenderRelayEndpoint]{weak.Make(initial)}
	dialer := &senderRelayTestDialer{dial: func(context.Context, relayv2.SenderConfig) (SenderConnection, error) {
		if got := activeReaders.Load(); got != 0 {
			t.Fatalf("dial retained %d readers from previous connections", got)
		}
		next := newRetiringSenderRelayEndpoint(&completionCalls)
		retired = append(retired, weak.Make(next))
		return NewSenderConnection(next), nil
	}}
	config := newSenderRelayTestConfig(t, initial, dialer, newSenderRelayTestClock())

	config.ObserveConnection = func(connection SenderConnection) func() {
		finished := make(chan struct{})
		go func() {
			defer close(finished)
			for range connection.LifecycleTrace() {
			}
		}()
		finish := func() { <-finished }
		activeReaders.Add(1)
		return func() {
			finish()
			activeReaders.Add(-1)
		}
	}
	lifecycle, err := NewSenderLifecycle(config)
	if err != nil {
		t.Fatal(err)
	}
	for index := range recoveryCount {
		if err := lifecycle.recover(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := activeReaders.Load(); got != 1 {
			t.Fatalf("recovery %d retained %d readers, want only current", index, got)
		}
		if got := completionCalls.Load(); got != int32(index+1) {
			t.Fatalf("recovery %d completed %d sources", index, got)
		}
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if err := lifecycle.Cleanup(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("cleanup = %v", err)
	}
	want := relayv2.LifecycleObservationCompletion{
		Enqueued: recoveryCount + 1,
		Loss:     relayv2.LifecycleObservationLoss{CapacityDropped: 2 * (recoveryCount + 1)},
	}
	for range 2 {
		if got := lifecycle.CompleteObservations(); got != want {
			t.Fatalf("completion = %+v, want %+v", got, want)
		}
	}
	if got := completionCalls.Load(); got != recoveryCount+1 || activeReaders.Load() != 0 {
		t.Fatalf("completed sources=%d active readers=%d", got, activeReaders.Load())
	}
	// The lifecycle and diagnostics owner stay live while all retired transport
	// objects become collectible; checking only Close would miss the old leak.
	runtime.GC()
	for index, reference := range retired {
		if reference.Value() != nil {
			t.Fatalf("retired connection %d is still reachable", index)
		}
	}
	runtime.KeepAlive(lifecycle)
}

func TestSenderRelayRetirementWaitsForTerminalObservation(t *testing.T) {
	var completionCalls atomic.Int32
	initial := newRetiringSenderRelayEndpoint(&completionCalls)
	initial.deferTerminal = true
	t.Cleanup(initial.finish)
	next := newRetiringSenderRelayEndpoint(&completionCalls)
	t.Cleanup(func() { _ = next.Close() })
	lifecycle := newSenderRelayTestLifecycle(t, initial, &senderRelayTestDialer{
		dial: func(context.Context, relayv2.SenderConfig) (SenderConnection, error) {
			return NewSenderConnection(next), nil
		},
	}, newSenderRelayTestClock())
	result := make(chan error, 1)
	go func() { result <- lifecycle.recover(t.Context()) }()
	senderRelayAwaitSignal(t, initial.closeStarted, "old transport close")
	if completionCalls.Load() != 0 {
		t.Fatal("producer diagnostics were cut before terminal retirement")
	}
	initial.finish()
	if err := senderRelayAwaitError(t, result); err != nil {
		t.Fatal(err)
	}
	if completionCalls.Load() != 1 {
		t.Fatal("terminal producer counters were not folded into history")
	}
}

func TestSenderRelayCanceledLateDialRetiresDiagnostics(t *testing.T) {
	var completionCalls atomic.Int32
	initial := newRetiringSenderRelayEndpoint(&completionCalls)
	late := newRetiringSenderRelayEndpoint(&completionCalls)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	lifecycle := newSenderRelayTestLifecycle(t, initial, &senderRelayTestDialer{
		dial: func(context.Context, relayv2.SenderConfig) (SenderConnection, error) {
			cancel()
			return NewSenderConnection(late), nil
		},
	}, newSenderRelayTestClock())
	var retiredReaders atomic.Int32
	lifecycle.config.ObserveConnection = func(SenderConnection) func() {
		return func() { retiredReaders.Add(1) }
	}
	if err := lifecycle.recover(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("late dial recovery = %v", err)
	}
	got := lifecycle.CompleteObservations()
	if got.Enqueued != 2 || got.Loss.CapacityDropped != 4 || completionCalls.Load() != 2 || retiredReaders.Load() != 1 {
		t.Fatalf("lost late-dial diagnostics: %+v calls=%d readers=%d", got, completionCalls.Load(), retiredReaders.Load())
	}
	if lifecycle.connection.valid() {
		t.Fatal("canceled dial left installed authority")
	}
}

func TestSenderRelayInstallCanceledDuringRegistrationCallbackRetiresConnection(t *testing.T) {
	var completionCalls atomic.Int32
	late := newRetiringSenderRelayEndpoint(&completionCalls)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	lifecycle := newSenderRelayTestLifecycle(t, nil, &senderRelayTestDialer{
		dial: func(context.Context, relayv2.SenderConfig) (SenderConnection, error) {
			return NewSenderConnection(late), nil
		},
	}, newSenderRelayTestClock())
	var retiredReaders atomic.Int32
	lifecycle.config.ObserveConnection = func(SenderConnection) func() {
		return func() { retiredReaders.Add(1) }
	}
	var observed []RegistrationState
	lifecycle.ObserveRegistration(func(update RegistrationUpdate) {
		observed = append(observed, update.State)
		if update.State == RegistrationAvailable {
			cancel()
		}
	})
	if err := lifecycle.WaitReady(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("WaitReady = %v, want context.Canceled", err)
	}
	got := lifecycle.CompleteObservations()
	if got.Enqueued != 1 || got.Loss.CapacityDropped != 2 || completionCalls.Load() != 1 || retiredReaders.Load() != 1 {
		t.Fatalf("canceled install did not retire diagnostics: %+v calls=%d readers=%d", got, completionCalls.Load(), retiredReaders.Load())
	}
	lifecycle.mu.Lock()
	installed, generation, reg := lifecycle.connection.valid(), lifecycle.generation, lifecycle.registration.State
	lifecycle.mu.Unlock()
	if installed || generation != 0 || reg != RegistrationPending {
		t.Fatalf("canceled install left state: installed=%v generation=%d registration=%v", installed, generation, reg)
	}
	if len(observed) != 3 || observed[0] != RegistrationPending || observed[1] != RegistrationAvailable || observed[2] != RegistrationPending {
		t.Fatalf("registration transitions = %v, want [Pending Available Pending]", observed)
	}
}

type releaseFailedHookPermit struct {
	onReleaseFailed func()
}

func (releaseFailedHookPermit) Admit() bool { return true }
func (releaseFailedHookPermit) Release()    {}
func (p releaseFailedHookPermit) ReleaseFailed() {
	if p.onReleaseFailed != nil {
		p.onReleaseFailed()
	}
}

func TestSenderRelayStopAfterFailedAttemptPreservesPendingRegistration(t *testing.T) {
	var attempts atomic.Int32
	clock := newSenderRelayTestClock()
	dialer := &senderRelayTestDialer{
		dial: func(context.Context, relayv2.SenderConfig) (SenderConnection, error) {
			attempts.Add(1)
			return SenderConnection{}, errors.New("transient startup failure")
		},
	}
	config := newSenderRelayTestConfig(t, nil, dialer, clock)
	var lifecycle *SenderLifecycle
	var observedAttempts []Attempt
	config.ObserveAttempt = func(attempt Attempt) {
		observedAttempts = append(observedAttempts, attempt)
	}
	config.Attempts = attemptControlFunc(func(context.Context) (AttemptPermit, error) {
		return releaseFailedHookPermit{
			onReleaseFailed: func() {
				if attempts.Load() != 2 {
					return
				}
				// StopRecovery races after recoveryCause succeeds and before the retry state transition.
				stopped := make(chan struct{})
				go func() {
					defer close(stopped)
					lifecycle.StopRecovery()
				}()
				<-stopped
			},
		}, nil
	})
	var err error
	lifecycle, err = NewSenderLifecycle(config)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var observed []RegistrationState
	lifecycle.ObserveRegistration(func(update RegistrationUpdate) {
		mu.Lock()
		observed = append(observed, update.State)
		mu.Unlock()
	})

	if err := lifecycle.WaitReady(t.Context()); !errors.Is(err, ErrStopped) {
		t.Fatalf("WaitReady = %v, want ErrStopped", err)
	}
	lifecycle.mu.Lock()
	stopping, reg := lifecycle.stopping, lifecycle.registration.State
	for _, state := range []RegistrationState{
		RegistrationRetrying,
		RegistrationNeedsUserAuthorization,
		RegistrationAvailable,
	} {
		lifecycle.setRegistrationLocked(state)
	}
	regAfterInvariantCheck := lifecycle.registration.State
	lifecycle.mu.Unlock()
	if !stopping || reg != RegistrationPending || regAfterInvariantCheck != RegistrationPending {
		t.Fatalf("stopped lifecycle state: stopping=%v registration=%v afterCheck=%v", stopping, reg, regAfterInvariantCheck)
	}
	mu.Lock()
	gotStates := slices.Clone(observed)
	mu.Unlock()
	wantStates := []RegistrationState{RegistrationPending, RegistrationRetrying, RegistrationPending}
	if !slices.Equal(gotStates, wantStates) {
		t.Fatalf("registration transitions = %v, want %v", gotStates, wantStates)
	}
	if waits := clock.Waits(); len(waits) != 1 {
		t.Fatalf("recovery waits = %v, want only attempt 1 backoff before stop", waits)
	}
	for _, event := range observedAttempts {
		if event.Number == 2 && (event.State == AttemptFailed || event.State == AttemptWaiting) {
			t.Fatalf("emitted post-stop retry diagnostic for attempt 2: %+v", event)
		}
	}
}
