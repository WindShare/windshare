// Package revisionwait owns receiver-side scheduling for authenticated sender
// capacity backpressure. Session adapters construct CapacitySignal only after
// authenticating a retryable capacity denial; TransferJob serializes file opens
// through one Waiter so waits share a bounded wall-clock budget and wake early
// on cancellation or protocol-session lifecycle changes.
package revisionwait

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/windshare/windshare/core/session/protocolsession"
)

const (
	MinimumRetryHint           = time.Millisecond
	MaximumRetryHint           = 30 * time.Second
	DefaultWaitBudget          = 2 * time.Minute
	MaximumWaitBudget          = 10 * time.Minute
	DefaultAdditiveJitterLimit = 250 * time.Millisecond
	MaximumAdditiveJitterLimit = time.Second
	DefaultVisibilityThreshold = 500 * time.Millisecond
	MaximumVisibilityThreshold = 5 * time.Second
)

var (
	ErrInvalidConfig         = errors.New("revision wait policy configuration is invalid")
	ErrInvalidCapacitySignal = errors.New("revision capacity signal is invalid")
	ErrWaitBudgetExhausted   = errors.New("revision capacity wait budget exhausted")
	ErrSessionEnded          = errors.New("revision wait protocol session ended")
	ErrJitterSource          = errors.New("revision capacity jitter source failed")
	ErrTimerContract         = errors.New("revision capacity timer contract failed")
)

// CapacitySignal carries scheduling authority only when returned directly by an
// authenticated session adapter. MatchCapacitySignal refuses wrapped errors so
// diagnostic error graphs cannot inherit retry authority.
type CapacitySignal struct {
	retryAfter        time.Duration
	protocolSession   protocolsession.ProtocolSessionID
	protocolOperation protocolsession.OperationID
}

func NewCapacitySignal(
	retryAfter time.Duration,
	session protocolsession.ProtocolSessionID,
	operation protocolsession.OperationID,
) (*CapacitySignal, error) {
	signal := &CapacitySignal{
		retryAfter:        retryAfter,
		protocolSession:   session,
		protocolOperation: operation,
	}
	if !signal.valid() {
		return nil, ErrInvalidCapacitySignal
	}
	return signal, nil
}

func (s *CapacitySignal) Error() string {
	if s == nil {
		return ErrInvalidCapacitySignal.Error()
	}
	return fmt.Sprintf("revision capacity is busy; retry after %s", s.retryAfter)
}

func (s *CapacitySignal) RetryAfter() time.Duration { return s.retryAfter }
func (s *CapacitySignal) ProtocolSession() protocolsession.ProtocolSessionID {
	return s.protocolSession
}
func (s *CapacitySignal) ProtocolOperation() protocolsession.OperationID { return s.protocolOperation }

func (s *CapacitySignal) valid() bool {
	return s != nil && s.retryAfter >= MinimumRetryHint && s.retryAfter <= MaximumRetryHint &&
		s.retryAfter%time.Millisecond == 0 &&
		!s.protocolSession.IsZero() && !s.protocolOperation.IsZero()
}

// MatchCapacitySignal accepts only a direct *CapacitySignal value; wrapping a
// signal in fmt.Errorf or errors.Join intentionally strips retry authority.
func MatchCapacitySignal(err error) (*CapacitySignal, bool) {
	signal, ok := err.(*CapacitySignal) //nolint:errorlint // Intentionally rejects wrapped signals.
	return signal, ok && signal.valid()
}

type Snapshot struct {
	ActiveWaiters   uint32
	ActiveSince     time.Time
	VisibleAfter    time.Time
	AccumulatedWait time.Duration
	Attempts        uint64
}

func (s Snapshot) Visible(now time.Time) bool {
	return s.ActiveWaiters != 0 && !s.VisibleAfter.IsZero() && !now.Before(s.VisibleAfter)
}

func (s Snapshot) ActiveDuration(now time.Time) time.Duration {
	if s.ActiveWaiters == 0 || s.ActiveSince.IsZero() || now.Before(s.ActiveSince) {
		return 0
	}
	return now.Sub(s.ActiveSince)
}

type TraceStage uint8

const (
	TraceRetryScheduled TraceStage = iota + 1
	TraceRetryReady
	TraceRetrySucceeded
	TraceBudgetPaused
	TraceWaitCanceled
	TraceSessionEnded
	TraceReleaseConfirmed
	TraceReleaseUnconfirmed
)

type Trace struct {
	Stage             TraceStage
	ProtocolSession   protocolsession.ProtocolSessionID
	ProtocolOperation protocolsession.OperationID
	Attempt           uint64
	Hint              time.Duration
	Jitter            time.Duration
	Delay             time.Duration
	AccumulatedWait   time.Duration
	ActiveWaiters     uint32
	Cause             error
}

type WaitOutcome uint8

const (
	WaitRetry WaitOutcome = iota + 1
	WaitBudgetPaused
	WaitCanceled
	WaitSessionEnded
	WaitReleaseUnconfirmed
)

// SessionWatchFunc blocks until expected is replaced, ends, or ctx is canceled.
// Returning a non-zero session ID different from expected authorizes an
// immediate retry on the replacement session; returning a zero ID or an error
// terminates waiting.
type SessionWatchFunc func(ctx context.Context, expected protocolsession.ProtocolSessionID) (protocolsession.ProtocolSessionID, error)

// WatchLifetime adapts a fixed single-session runtime context to SessionWatchFunc.
func WatchLifetime(session protocolsession.ProtocolSessionID, lifetime context.Context) SessionWatchFunc {
	return func(ctx context.Context, expected protocolsession.ProtocolSessionID) (protocolsession.ProtocolSessionID, error) {
		if session.IsZero() || lifetime == nil || expected.IsZero() {
			return protocolsession.ProtocolSessionID{}, ErrSessionEnded
		}
		if expected != session {
			if lifetime.Err() != nil {
				return protocolsession.ProtocolSessionID{}, lifetimeCause(lifetime)
			}
			return session, nil
		}
		select {
		case <-ctx.Done():
			return protocolsession.ProtocolSessionID{}, context.Cause(ctx)
		case <-lifetime.Done():
			return protocolsession.ProtocolSessionID{}, lifetimeCause(lifetime)
		}
	}
}

func lifetimeCause(lifetime context.Context) error {
	if cause := context.Cause(lifetime); cause != nil {
		return cause
	}
	return ErrSessionEnded
}

type Config struct {
	WaitBudget          time.Duration
	AdditiveJitterLimit time.Duration
	VisibilityThreshold time.Duration
	WatchSession        SessionWatchFunc
	// Optional deterministic hooks for tests; nil uses wall clock, time.NewTimer, and crypto/rand.
	Now    func() time.Time
	After  func(time.Duration) (<-chan time.Time, func() bool)
	Jitter func(limit time.Duration) (time.Duration, error)
}

type Waiter struct {
	budget              time.Duration
	jitterLimit         time.Duration
	visibilityThreshold time.Duration
	watchSession        SessionWatchFunc
	now                 func() time.Time
	after               func(time.Duration) (<-chan time.Time, func() bool)
	jitter              func(time.Duration) (time.Duration, error)

	mu          sync.Mutex
	active      bool
	activeSince time.Time
	accumulated time.Duration
	attempts    uint64
	opAttempts  uint64
	lastSignal  *CapacitySignal
}

func NewWaiter(config Config) (*Waiter, error) {
	if config.WaitBudget == 0 {
		config.WaitBudget = DefaultWaitBudget
	}
	if config.AdditiveJitterLimit == 0 {
		config.AdditiveJitterLimit = DefaultAdditiveJitterLimit
	}
	if config.VisibilityThreshold == 0 {
		config.VisibilityThreshold = DefaultVisibilityThreshold
	}
	if config.Now == nil {
		config.Now = time.Now
	}
	if config.After == nil {
		config.After = wallAfter
	}
	if config.Jitter == nil {
		config.Jitter = defaultJitter
	}
	if config.WaitBudget <= 0 || config.WaitBudget > MaximumWaitBudget ||
		config.AdditiveJitterLimit < 0 || config.AdditiveJitterLimit > MaximumAdditiveJitterLimit ||
		config.VisibilityThreshold < 0 || config.VisibilityThreshold > MaximumVisibilityThreshold ||
		config.WatchSession == nil {
		return nil, ErrInvalidConfig
	}
	return &Waiter{
		budget:              config.WaitBudget,
		jitterLimit:         config.AdditiveJitterLimit,
		visibilityThreshold: config.VisibilityThreshold,
		watchSession:        config.WatchSession,
		now:                 config.Now,
		after:               config.After,
		jitter:              config.Jitter,
	}, nil
}

// CanAffordMaxBackoff reports whether a speculative request can tolerate any
// valid sender hint plus jitter. An exact fit pauses without retrying in sleep.
func (w *Waiter) CanAffordMaxBackoff(ctx context.Context) bool {
	delay := MaximumRetryHint + w.jitterLimit
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= delay {
		return false
	}
	return w.budget-w.Snapshot().AccumulatedWait > delay
}

func (w *Waiter) Snapshot() Snapshot {
	if w == nil {
		return Snapshot{}
	}
	now := w.now()
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.snapshotLocked(now)
}

func (w *Waiter) snapshotLocked(now time.Time) Snapshot {
	accumulated := w.accumulated
	var activeCount uint32
	var visibleAfter time.Time
	if w.active {
		activeCount = 1
		if !w.activeSince.IsZero() && now.After(w.activeSince) {
			accumulated = saturatingDurationAdd(accumulated, now.Sub(w.activeSince))
		}
		visibleAfter = w.activeSince.Add(w.visibilityThreshold)
	}
	return Snapshot{
		ActiveWaiters:   activeCount,
		ActiveSince:     w.activeSince,
		VisibleAfter:    visibleAfter,
		AccumulatedWait: accumulated,
		Attempts:        w.attempts,
	}
}

// ReleaseOutcome distinguishes authenticated progress from local cleanup ending
// without confirmation. Only the former can justify a release-dependent retry.
type ReleaseOutcome uint8

const (
	ReleaseConfirmed ReleaseOutcome = iota + 1
	ReleaseUnconfirmed
)

func (w *Waiter) Wait(
	ctx context.Context,
	signal *CapacitySignal,
	observe func(Snapshot),
	trace func(Trace),
) (WaitOutcome, error) {
	return w.wait(ctx, signal, retryPolicy{}, observe, trace)
}

// WaitInteractive skips group jitter for a user action. A nil confirmation
// allows a prompt retry at RetryAfter. Further retries can require evidence of
// progress without starting a new budget or relaxing the latest sender hint.
func (w *Waiter) WaitInteractive(
	ctx context.Context,
	signal *CapacitySignal,
	confirmation <-chan ReleaseOutcome,
	trace func(Trace),
) (WaitOutcome, error) {
	return w.wait(ctx, signal, retryPolicy{interactive: true, release: confirmation}, nil, trace)
}

type retryPolicy struct {
	interactive bool
	release     <-chan ReleaseOutcome
}

func (w *Waiter) wait(
	ctx context.Context,
	signal *CapacitySignal,
	policy retryPolicy,
	observe func(Snapshot),
	trace func(Trace),
) (WaitOutcome, error) {
	if w == nil || ctx == nil || !signal.valid() {
		return 0, ErrInvalidCapacitySignal
	}
	now := w.now()
	w.mu.Lock()
	// Session ownership is validated by the caller before scheduling. Allowing an
	// active wait to continue across authenticated session replacements keeps the
	// shared wall-clock budget and visibility threshold continuous even when
	// replacement happens after timer wakeup during the retry RPC.
	if !w.active {
		w.active = true
		w.activeSince = now
		w.opAttempts = 0
	}
	w.attempts++
	w.opAttempts++
	attempt := w.opAttempts
	w.lastSignal = signal
	snap := w.snapshotLocked(now)
	remaining := max(w.budget-snap.AccumulatedWait, 0)
	w.mu.Unlock()

	callObserve(observe, snap)
	if policy.interactive {
		// Priority is acquired before the first wait. Its deadline can therefore
		// expire sooner than the waiter's clock, even with identical budgets.
		if cause := context.Cause(ctx); cause != nil {
			return w.finish(TraceWaitCanceled, cause, WaitCanceled, observe, trace)
		}
		if deadline, ok := ctx.Deadline(); ok {
			remaining = min(remaining, deadline.Sub(now))
		}
	}
	if remaining <= 0 || (policy.interactive && signal.RetryAfter() >= remaining) {
		return w.finish(TraceBudgetPaused, ErrWaitBudgetExhausted, WaitBudgetPaused, observe, trace)
	}
	var jitter time.Duration
	if !policy.interactive {
		var err error
		jitter, err = w.jitter(w.jitterLimit)
		if err != nil || jitter < 0 || jitter > w.jitterLimit {
			w.Stop(observe)
			return 0, errors.Join(ErrJitterSource, err)
		}
	}
	delay := saturatingDurationAdd(signal.RetryAfter(), jitter)
	waitFor := min(delay, remaining)
	budgetBound := delay >= remaining
	callTrace(trace, Trace{
		Stage:             TraceRetryScheduled,
		ProtocolSession:   signal.ProtocolSession(),
		ProtocolOperation: signal.ProtocolOperation(),
		Attempt:           attempt,
		Hint:              signal.RetryAfter(),
		Jitter:            jitter,
		Delay:             waitFor,
		AccumulatedWait:   snap.AccumulatedWait,
		ActiveWaiters:     snap.ActiveWaiters,
	})
	if waitFor <= 0 {
		return w.finish(TraceBudgetPaused, ErrWaitBudgetExhausted, WaitBudgetPaused, observe, trace)
	}
	return w.sleep(ctx, signal, waitFor, budgetBound, policy.release, observe, trace)
}

type wakeReason uint8

const (
	retryReady wakeReason = iota
	budgetElapsed
	releaseUnconfirmed
	sessionChanged
	waitCanceled
	timerInvalid
)

// One watch spans both phases. A replacement supersedes the old sender's
// delay and release, while cancellation must join the watch before returning.
func (w *Waiter) sleep(
	ctx context.Context,
	signal *CapacitySignal,
	delay time.Duration,
	budgetBound bool,
	release <-chan ReleaseOutcome,
	observe func(Snapshot),
	trace func(Trace),
) (WaitOutcome, error) {
	watchCtx, cancelWatch := context.WithCancel(ctx)
	var next protocolsession.ProtocolSessionID
	var sessionErr error
	changed := make(chan struct{})
	go func() {
		defer close(changed)
		next, sessionErr = w.watchSession(watchCtx, signal.ProtocolSession())
	}()

	reason := w.await(ctx, changed, delay, release, trace)
	cancelWatch()
	<-changed
	if cause := context.Cause(ctx); cause != nil {
		return w.finish(TraceWaitCanceled, cause, WaitCanceled, observe, trace)
	}
	switch reason {
	case releaseUnconfirmed:
		return w.finish(TraceReleaseUnconfirmed, nil, WaitReleaseUnconfirmed, observe, trace)
	case timerInvalid:
		w.Stop(observe)
		return 0, ErrTimerContract
	case sessionChanged:
		if sessionErr != nil || next.IsZero() || next == signal.ProtocolSession() {
			if sessionErr == nil {
				sessionErr = ErrSessionEnded
			}
			return w.finish(TraceSessionEnded, sessionErr, WaitSessionEnded, observe, trace)
		}
	}
	snap := w.Snapshot()
	callObserve(observe, snap)
	if reason != sessionChanged && (budgetBound || reason == budgetElapsed || snap.AccumulatedWait >= w.budget) {
		return w.finish(TraceBudgetPaused, ErrWaitBudgetExhausted, WaitBudgetPaused, observe, trace)
	}
	w.traceLast(TraceRetryReady, nil, snap, trace)
	return WaitRetry, nil
}

func (w *Waiter) await(ctx context.Context, changed <-chan struct{}, delay time.Duration, release <-chan ReleaseOutcome, trace func(Trace)) wakeReason {
	timer, stop := w.after(delay)
	if timer == nil {
		return timerInvalid
	}
	if stop != nil {
		defer stop()
	}
	// Confirmation and backoff run concurrently. A failed release can abandon
	// the extra attempt immediately, even before the sender's minimum elapses.
	var budget <-chan time.Time
	if release != nil {
		remaining := w.budget - w.Snapshot().AccumulatedWait
		if remaining <= 0 {
			return budgetElapsed
		}
		var stopBudget func() bool
		budget, stopBudget = w.after(remaining)
		if budget == nil {
			return timerInvalid
		}
		if stopBudget != nil {
			defer stopBudget()
		}
	}
	for timer != nil || release != nil {
		select {
		case <-ctx.Done():
			return waitCanceled
		case <-changed:
			return sessionChanged
		case <-budget:
			return budgetElapsed
		case <-timer:
			timer = nil
		case result := <-release:
			if result != ReleaseConfirmed {
				return releaseUnconfirmed
			}
			w.traceLast(TraceReleaseConfirmed, nil, w.Snapshot(), trace)
			release = nil
		}
	}
	return retryReady
}

func (w *Waiter) Succeed(observe func(Snapshot), trace func(Trace)) {
	if w == nil {
		return
	}
	_, _ = w.finish(TraceRetrySucceeded, nil, 0, observe, trace)
}

func (w *Waiter) Cancel(cause error, observe func(Snapshot), trace func(Trace)) {
	if w == nil {
		return
	}
	if cause == nil {
		cause = context.Canceled
	}
	_, _ = w.finish(TraceWaitCanceled, cause, WaitCanceled, observe, trace)
}

// Stop clears active wait progress without emitting a terminal wait trace when
// another error supersedes capacity retry authority.
func (w *Waiter) Stop(observe func(Snapshot)) {
	if w == nil {
		return
	}
	now := w.now()
	w.mu.Lock()
	if !w.active {
		w.mu.Unlock()
		return
	}
	snap := w.deactivateLocked(now)
	w.mu.Unlock()
	callObserve(observe, snap)
}

func (w *Waiter) finish(
	stage TraceStage,
	cause error,
	outcome WaitOutcome,
	observe func(Snapshot),
	trace func(Trace),
) (WaitOutcome, error) {
	now := w.now()
	w.mu.Lock()
	if !w.active {
		w.mu.Unlock()
		return outcome, cause
	}
	signal := w.lastSignal
	attempt := w.opAttempts
	snap := w.deactivateLocked(now)
	w.mu.Unlock()

	callObserve(observe, snap)
	callTrace(trace, buildTrace(stage, signal, attempt, snap, cause))
	return outcome, cause
}

func (w *Waiter) deactivateLocked(now time.Time) Snapshot {
	if !w.activeSince.IsZero() && now.After(w.activeSince) {
		w.accumulated = saturatingDurationAdd(w.accumulated, now.Sub(w.activeSince))
	}
	w.active = false
	w.activeSince = time.Time{}
	w.opAttempts = 0
	w.lastSignal = nil
	return w.snapshotLocked(now)
}

func (w *Waiter) traceLast(stage TraceStage, cause error, snap Snapshot, trace func(Trace)) {
	w.mu.Lock()
	signal := w.lastSignal
	attempt := w.opAttempts
	w.mu.Unlock()
	callTrace(trace, buildTrace(stage, signal, attempt, snap, cause))
}

func buildTrace(stage TraceStage, signal *CapacitySignal, attempt uint64, snap Snapshot, cause error) Trace {
	event := Trace{
		Stage:           stage,
		Attempt:         attempt,
		AccumulatedWait: snap.AccumulatedWait,
		ActiveWaiters:   snap.ActiveWaiters,
		Cause:           cause,
	}
	if signal != nil {
		event.ProtocolSession = signal.ProtocolSession()
		event.ProtocolOperation = signal.ProtocolOperation()
		event.Hint = signal.RetryAfter()
	}
	return event
}

func callObserve(observe func(Snapshot), snap Snapshot) {
	if observe == nil {
		return
	}
	defer func() { _ = recover() }()
	observe(snap)
}

func callTrace(trace func(Trace), event Trace) {
	if trace == nil {
		return
	}
	defer func() { _ = recover() }()
	trace(event)
}

func wallAfter(delay time.Duration) (<-chan time.Time, func() bool) {
	timer := time.NewTimer(delay)
	return timer.C, timer.Stop
}

func defaultJitter(limit time.Duration) (time.Duration, error) {
	if limit <= 0 {
		return 0, nil
	}
	var encoded [8]byte
	if _, err := io.ReadFull(rand.Reader, encoded[:]); err != nil {
		return 0, err
	}
	return time.Duration(binary.LittleEndian.Uint64(encoded[:]) % (uint64(limit) + 1)), nil
}

func saturatingDurationAdd(left, right time.Duration) time.Duration {
	if right > 0 && left > time.Duration(1<<63-1)-right {
		return time.Duration(1<<63 - 1)
	}
	return left + right
}
