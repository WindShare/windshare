package relayset

import (
	"context"
	"errors"
	"time"
)

// One window bounds all initial dials and discovery. A standalone NewReceiver
// has no automatic dial retries. A replacement can have an unlimited window.
type joinWindow struct {
	started  time.Time
	deadline time.Time
	mode     receiverOpenMode
}

func (w *joinWindow) expired(now time.Time) bool {
	return w != nil && !w.deadline.IsZero() && !now.Before(w.deadline)
}

func (receiver *Receiver) waitInitial(delay time.Duration, wake <-chan struct{}) error {
	clock := receiver.config.Clock
	w := receiver.window
	if w != nil && !w.deadline.IsZero() {
		delay = min(delay, w.deadline.Sub(clock.Now()))
	}
	if err := clock.Wait(receiver.initialCtx, max(0, delay), wake); err != nil {
		return err
	}
	if w.expired(clock.Now()) {
		return w.mode.expiry()
	}
	return receiver.initialCtx.Err()
}

// ReceiverJoinFailure keeps all diagnostic evidence, including refusals
// that no longer explain why the remaining routes could not connect.
type ReceiverJoinFailure struct {
	causes    []error
	retryable []retryableRoute
	receiverRetryDeadline
}

type retryableRoute struct {
	endpoint string
	cause    error
}

func (failure *ReceiverJoinFailure) Error() string {
	if cause := errors.Join(failure.causes...); cause != nil {
		return cause.Error()
	}
	return "receiver could not join any relay endpoint"
}

func (failure *ReceiverJoinFailure) Unwrap() []error { return append([]error(nil), failure.causes...) }

func (failure *ReceiverJoinFailure) RetryEndpoints() []string {
	endpoints := make([]string, len(failure.retryable))
	for i, route := range failure.retryable {
		endpoints[i] = route.endpoint
	}
	return endpoints
}

// RetryCause limits recovery advice to routes that could still admit this
// receiver. A nil cause leaves the original refusal or discovery error in charge.
func (failure *ReceiverJoinFailure) RetryCause() error {
	if len(failure.retryable) == 1 {
		return failure.retryable[0].cause
	}
	causes := make([]error, len(failure.retryable))
	for i, route := range failure.retryable {
		causes[i] = route.cause
	}
	return errors.Join(causes...)
}

type joinRoutePhase uint8

const (
	joinFirstDial joinRoutePhase = iota
	joinStandby
	joinRetrying
	joinFinished
)

type joinRoute struct {
	phase joinRoutePhase
	err   error
}

// Standby admission belongs to the join. Once admitted, its worker owns
// retry timing just like a preferred route.
type receiverJoin struct {
	routes       map[string]joinRoute
	discovering  bool
	discoveryErr error
}

// Ordinary retries can follow the winner into demand-driven lane attachment.
// A blocked standby can only wait for repair until the replacement publishes.
// A nil lifetime ends the worker without scheduling another dial.
func (receiver *Receiver) retryLifetimeLocked(endpoint string, err error) context.Context {
	recovery := receiver.config.recovery
	if !receiverEndpointRetryable(err) {
		return nil
	}
	if !recovery.routeLocked(endpoint).standby() {
		return receiver.ctx
	}
	if receiver.window != nil && receiver.window.mode == replaceGeneration &&
		recovery.connectedWave != 0 && receiver.waveID > recovery.connectedWave {
		return receiver.initialCtx
	}
	return nil
}

func (receiver *Receiver) joinFailureLocked() *ReceiverJoinFailure {
	join, candidates := &receiver.joining, receiver.candidates
	if join.discovering {
		return nil
	}
	failure := &ReceiverJoinFailure{}
	for _, endpoint := range candidates.endpoints {
		route, admitted := join.routes[endpoint]
		if !admitted || route.phase == joinStandby {
			continue
		}
		if route.phase != joinFinished {
			return nil
		}
		err := route.err
		failure.causes = append(failure.causes, err)
		if receiver.retryLifetimeLocked(endpoint, err) != nil {
			failure.retryable = append(failure.retryable, retryableRoute{endpoint: endpoint, cause: err})
		}
	}
	// A cooldown may outlast the join without a refresh. Only the current
	// snapshot can explain an unresolved alias after a passive wake.
	if join.discoveryErr != nil {
		failure.causes = append(failure.causes, join.discoveryErr)
	} else if pending := candidates.pending; pending != nil && pending.Cause != nil {
		failure.causes = append(failure.causes, pending.Cause)
	}
	return failure
}

// Completion decides whether the join has any remaining way to succeed.
// Retry timing belongs to the individual routes, including while a directory
// read or a different relay's handshake is still outstanding.
func (receiver *Receiver) finishInitial(url string, err error) {
	recovery := receiver.config.recovery
	recovery.mu.Lock()
	defer recovery.mu.Unlock()
	receiver.mu.Lock()
	defer receiver.mu.Unlock()
	select {
	case <-receiver.ready:
		return
	default:
	}
	if recovery.terminal != nil {
		receiver.failure = recovery.terminal
		close(receiver.ready)
		receiver.cancelInitial(recovery.terminal)
		return
	}
	// Shutdown can interrupt a dial or a directory read. Preserve the
	// reason the join ended instead of reporting a user cancellation.
	if errors.Is(err, context.Canceled) && receiver.initialCtx.Err() != nil {
		err = context.Cause(receiver.initialCtx)
	}
	if url == "" {
		receiver.joining.discovering = false
		receiver.joining.discoveryErr = err
	} else {
		receiver.joining.routes[url] = joinRoute{phase: joinFinished, err: err}
	}
	receiver.startStandbyLocked()
	failure := receiver.joinFailureLocked()
	if failure == nil {
		return
	}
	if receiver.initialCtx.Err() == nil && receiver.candidates.pending == nil && len(failure.retryable) == 0 {
		recheck := recovery.recheckStopsLocked(receiver.candidates.endpoints, receiver.waveID)
		for _, endpoint := range recheck {
			receiver.startRoute(endpoint)
		}
		if len(recheck) != 0 {
			return
		}
	}
	failure.receiverRetryDeadline = receiver.candidates.retryDeadline(receiver.config.Clock, func(endpoint string) time.Time {
		if route := recovery.routes[endpoint]; route != nil {
			return route.backoff.until
		}
		return time.Time{}
	})
	receiver.failure = failure
	close(receiver.ready)
	receiver.cancelInitial(nil)
}

// Hold recovery.mu then receiver.mu so late directory results take the
// same path as original candidates, even if a sibling is publishing.
func (receiver *Receiver) startCandidatesLocked(endpoints []string) {
	for _, endpoint := range endpoints {
		if _, started := receiver.joining.routes[endpoint]; started {
			continue
		}
		if receiver.config.recovery.routeLocked(endpoint).standby() {
			if receiver.runtime == nil {
				receiver.joining.routes[endpoint] = joinRoute{phase: joinStandby}
			}
			continue
		}
		receiver.startRoute(endpoint)
	}
	receiver.startStandbyLocked()
}

// Ordinary reconnects must not probe a blocked proxy. Once every preferred
// route has failed or hit a cooldown, none of their retry delays bind a backup.
func (receiver *Receiver) startStandbyLocked() {
	recovery := receiver.config.recovery
	if receiver.runtime != nil || recovery.terminal != nil || receiver.initialCtx.Err() != nil {
		return
	}
	for _, endpoint := range receiver.candidates.endpoints {
		if route, ok := receiver.joining.routes[endpoint]; ok && route.phase == joinFirstDial {
			return
		}
	}
	for _, endpoint := range receiver.candidates.endpoints {
		if receiver.joining.routes[endpoint].phase != joinStandby {
			continue
		}
		recovery.traceProxyFailoverLocked(endpoint, receiver.waveID)
		receiver.startRoute(endpoint)
	}
}

func (receiver *Receiver) startRoute(endpoint string) {
	if receiver.runtime == nil {
		receiver.joining.routes[endpoint] = joinRoute{phase: joinFirstDial}
	}
	receiver.workers.Go(func() { receiver.run(endpoint) })
}

// A retired lane may have reported a stop while this dial was in flight.
// Suppress the retry without promoting the hint to a fresh confirmation.
func (receiver *Receiver) prepareJoinRetry(endpoint string) bool {
	recovery := receiver.config.recovery
	recovery.mu.Lock()
	defer recovery.mu.Unlock()
	if recovery.terminal != nil || recovery.rejectionLocked(endpoint, recovery.options.Clock.Now()) != nil {
		return false
	}
	receiver.mu.Lock()
	defer receiver.mu.Unlock()
	if route, ok := receiver.joining.routes[endpoint]; ok && route.phase == joinFirstDial {
		receiver.joining.routes[endpoint] = joinRoute{phase: joinRetrying}
		receiver.startStandbyLocked()
	}
	return true
}

// Reopening the race makes previous stop receipts hints. An old reply must
// never combine with a later retry to discard a resumable transfer.
func (receiver *Receiver) resumeJoin() bool {
	recovery := receiver.config.recovery
	recovery.mu.Lock()
	defer recovery.mu.Unlock()
	if receiver.initialCtx.Err() != nil || recovery.terminal != nil || receiver.waveID <= recovery.connectedWave {
		return false
	}
	receiver.mu.Lock()
	defer receiver.mu.Unlock()
	if receiver.window == nil {
		receiver.joining.discovering = true
		return true
	}
	recovery.nextWaveID++
	receiver.waveID = recovery.nextWaveID
	// While another route retries, even a stopped relay becomes eligible
	// again once the suppression interval ends.
	now := recovery.options.Clock.Now()
	for _, endpoint := range receiver.candidates.endpoints {
		if route, admitted := receiver.joining.routes[endpoint]; admitted && route.phase != joinFinished {
			continue
		}
		route := recovery.routes[endpoint]
		if route != nil && route.stop != nil && !now.Before(route.stop.probeAt) && recovery.rejectionLocked(endpoint, now) == nil {
			receiver.startRoute(endpoint)
		}
	}
	return true
}

func (receiver *Receiver) round() uint64 {
	recovery := receiver.config.recovery
	recovery.mu.Lock()
	defer recovery.mu.Unlock()
	return receiver.waveID
}

func (receiver *Receiver) joinFailure(ctx, waitCtx context.Context, err error, initial bool) error {
	receiver.cancelInitial(err)
	receiver.Close()
	// A deadline may win WaitReady while a candidate delivers an authenticated
	// stop. Close joins every candidate before we decide what to report.
	if stop := receiver.SenderStop(); stop != nil {
		receiver.traceSelection(true)
		return stop
	}
	stopped := receiver.AllRelaysStopped()
	receiver.traceSelection(stopped)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if stopped {
		return errors.Join(ErrReceiverShareStopped, err)
	}
	if initial && receiver.allRelaysFailedDescriptorAuth() {
		return errors.Join(ErrReceiverDescriptorAuthentication, err)
	}
	if receiver.failure != nil {
		err = receiver.failure
	}
	if !isShareWideJoinTerminal(err) && (waitCtx.Err() != nil || receiver.window.expired(receiver.config.Clock.Now())) {
		return errors.Join(receiver.window.mode.expiry(), err)
	}
	return err
}
