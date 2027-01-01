package task

import (
	"context"
	"errors"
	"io"
	"sync"
	"time"

	"github.com/windshare/windshare/core/diagnostics"

	"github.com/windshare/windshare/core/observationstream"
)

type Config[T any] struct {
	Diagnostics         diagnostics.Sink
	ID                  ID
	Now                 func() time.Time
	Random              io.Reader
	CleanupTimeout      time.Duration
	ObservationCapacity observationstream.Capacity
	Run                 func(context.Context, Control) Completion[T]
	Completed           func(error)
	Project             func(Observation, func(Observation) bool) bool
}

type Task[T any] struct {
	mu           sync.Mutex
	id           ID
	state        State
	completing   bool
	reason       StopReason
	cancel       context.CancelCauseFunc
	done         chan struct{}
	changed      chan struct{}
	producer     observationstream.Producer[Observation]
	observations observationstream.Consumer[Observation]
	now          func() time.Time
	result       Result[T]
	project      func(Observation, func(Observation) bool) bool
	publish      func(Observation) bool
}

func Start[T any](parent context.Context, config Config[T]) (*Task[T], error) {
	if parent == nil || config.ID == "" || config.Now == nil || config.Random == nil ||
		config.CleanupTimeout <= 0 || config.Run == nil {
		return nil, errors.New("task requires identity, context, dependencies and runner")
	}
	producer, observations, err := observationstream.New[Observation](config.ObservationCapacity)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancelCause(context.WithoutCancel(parent))
	started := config.Now()
	current := &Task[T]{
		id: config.ID, state: Running, cancel: cancel, done: make(chan struct{}), changed: make(chan struct{}),
		producer: producer, observations: observations, now: config.Now,
		result: Result[T]{StartedAt: started}, project: config.Project, publish: producer.TryPublish,
	}
	current.emit(Lifecycle{State: Running})
	stopParent := context.AfterFunc(parent, func() {
		// A runner may need to distinguish a direct user decision from an
		// interrupted caller even when both settle as Cancelled.
		switch cause := context.Cause(parent); {
		case errors.Is(parent.Err(), context.DeadlineExceeded), errors.Is(cause, context.DeadlineExceeded):
			current.stop(Cancelled, context.DeadlineExceeded)
		case errors.Is(cause, ErrUserCancelled):
			current.stop(Cancelled, ErrUserCancelled)
		default:
			current.Stop(Reason(parent))
		}
	})
	control := Control{
		ID: config.ID, Now: config.Now, Random: config.Random, Emit: current.emit, Diagnostics: config.Diagnostics,
		StateChanged: current.notifyChanged, Stop: current.Stop,
		WhileRunning: func(decide func()) bool {
			current.mu.Lock()
			defer current.mu.Unlock()
			// The parent cancellation callback may still be waiting to run.
			if current.state != Running || current.completing || parent.Err() != nil {
				return false
			}
			decide()
			return true
		},
		CleanupContext: func() (context.Context, context.CancelFunc) {
			// Cleanup keeps caller values for tracing but cannot inherit a deadline
			// or cancellation that caused the task to stop.
			return context.WithTimeout(context.WithoutCancel(parent), config.CleanupTimeout)
		},
	}
	go func() {
		completion := config.Run(ctx, control)
		completion.Settlement = completion.Checked()
		stopParent()
		current.mu.Lock()
		// Freeze stop admission before running Completed outside mu so a late
		// Stop cannot alter StopReason or emit Stopping after Run returns, while
		// Finished remains unobservable until Done closes atomically below.
		current.completing = true
		stopReason := current.reason
		current.mu.Unlock()
		cancel(nil)
		if config.Completed != nil {
			config.Completed(completion.LocalCleanupError())
		}
		current.mu.Lock()
		current.state = Finished
		current.result.Completion = completion
		current.result.StopReason = stopReason
		current.result.FinishedAt = config.Now()
		current.emit(Lifecycle{State: Finished, StopReason: stopReason, Settlement: completion.Settlement})
		current.result.Observations = current.producer.Complete()
		close(current.done)
		current.notifyLocked()
		current.mu.Unlock()
	}()
	return current, nil
}

func (current *Task[T]) ID() ID { return current.id }

func (current *Task[T]) State() State {
	current.mu.Lock()
	defer current.mu.Unlock()
	return current.state
}

func (current *Task[T]) Done() <-chan struct{} { return current.done }

func (current *Task[T]) Observations() <-chan Observation { return current.observations }

// Cancel ends execution. Canceling a Wait context only detaches that waiter.
func (current *Task[T]) Cancel() { current.Stop(Cancelled) }

// Stop is kept inside the engine boundary so callers can only explicitly stop a
// share or cancel a task, while the application owns the close reason.
func (current *Task[T]) Stop(reason StopReason) {
	current.stop(reason, reason.cause())
}

func (current *Task[T]) stop(reason StopReason, cause error) {
	if cause == nil {
		return
	}
	current.mu.Lock()
	defer current.mu.Unlock()
	if current.state != Running || current.completing {
		return
	}
	current.state = Stopping
	current.reason = reason
	current.emit(Lifecycle{State: Stopping, StopReason: reason})
	current.cancel(cause)
	current.notifyLocked()
}

func (current *Task[T]) Wait(ctx context.Context) (Result[T], error) {
	// A completed result wins even when the caller canceled while it was being
	// published; this makes repeated queries for a settled task deterministic.
	select {
	case <-current.done:
		return current.finalResult(), nil
	default:
	}
	select {
	case <-current.done:
		return current.finalResult(), nil
	case <-ctx.Done():
		return Result[T]{}, ctx.Err()
	}
}

func (current *Task[T]) finalResult() Result[T] {
	current.mu.Lock()
	defer current.mu.Unlock()
	return current.result
}

func (current *Task[T]) emit(event Event) bool {
	if event == nil {
		return false
	}
	envelope := Observation{TaskID: current.id, At: current.now(), Event: event}
	if current.project == nil {
		return current.producer.TryPublish(envelope)
	}
	// Bind the queue publisher once; capturing each envelope here would allocate
	// even when a slow observer has already filled the bounded queue.
	return current.project(envelope, current.publish)
}
