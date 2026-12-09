package receive

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/windshare/windshare/connectivity/v2peer/peerset"
	"github.com/windshare/windshare/core/downloadmetrics"
	"github.com/windshare/windshare/core/session/receivercontinuation"

	receiversession "github.com/windshare/windshare/core/session/receiversession"
	transferlanes "github.com/windshare/windshare/core/transfer/lanes"
)

// receiveOperation retains output authority and metrics while replacing its
// synchronized session/admission pair. Shutdown joins replacements before taking
// the final ownership snapshot so no generation can outlive task completion.
type receiveOperation struct {
	runner       *runner
	input        preparedRequest
	output       getOutputPreparation
	observation  getObservation
	metrics      *downloadmetrics.Metrics
	tracker      *Tracker
	options      receiverPeerOptions
	continuation *receivercontinuation.Session

	mu             sync.Mutex
	session        *getReceiverSession
	execution      *getTransferExecution
	replacementErr error
}

func (g *receiveOperation) recordReplacementError(err error) {
	if err == nil {
		return
	}
	g.mu.Lock()
	g.replacementErr = err
	g.mu.Unlock()
}

func (g *receiveOperation) replacementFailure() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.replacementErr
}

func (g *receiveOperation) close() cleanupErrors {
	if g.continuation != nil {
		g.continuation.Close()
	}
	g.mu.Lock()
	session, execution := g.session, g.execution
	g.mu.Unlock()
	execution.Close()
	session.Close()
	cleanup := g.observation.cleanupFailures()
	if session != nil && session.runtime != nil {
		cleanup.runtime = errors.Join(cleanup.runtime, session.runtime.CleanupError())
	}
	if g.options.native != nil {
		cleanupCtx, cancel := g.runner.control.CleanupContext()
		cleanup.runtime = errors.Join(cleanup.runtime, g.options.native.Close(cleanupCtx))
		cancel()
	}
	g.observation.complete()
	return cleanup
}

func (g *receiveOperation) replace(ctx context.Context, _ *receiversession.Runtime) (*receiversession.Runtime, error) {
	if g.tracker != nil {
		g.tracker.SetPhase(PhaseReconnecting)
	}
	g.mu.Lock()
	oldSession, oldExecution := g.session, g.execution
	g.mu.Unlock()
	oldExecution.CloseWithReason(ReceiverLocalStopRuntimeSessionFailure)
	oldSession.Close()
	if err := oldSession.runtime.CleanupError(); err != nil {
		g.observation.recordRuntimeCleanup(err)
		return nil, err
	}
	g.options.native.CloseSession([16]byte(oldSession.runtime.ProtocolSessionID()))
	g.observation.completeGeneration()
	next, err := oldSession.recovery.replace(ctx)
	if err != nil {
		// Record only recovery-owned failures; a canceled continuation context
		// means caller cancellation or task teardown stopped the flight.
		if ctx.Err() == nil {
			g.recordReplacementError(err)
		}
		return nil, err
	}
	next.runtime.BindDownloadMetrics(g.metrics)
	nextExecution, step := g.runner.prepareGetConnectivity(ctx, g.input, g.output, next.runtime, g.observation, g.options)
	if step != stepReady {
		next.Close()
		cause := replacementAdmissionCause(g.observation.failureSnapshot())
		if ctx.Err() == nil {
			g.recordReplacementError(cause)
		}
		return nil, errors.Join(errors.New("replacement content admission failed"), cause)
	}
	nextExecution.paths.resetGeneration()
	g.mu.Lock()
	g.session, g.execution = next, nextExecution
	g.mu.Unlock()
	generation := GenerationChanged{Previous: oldSession.runtime.ProtocolSessionID(), Current: next.runtime.ProtocolSessionID()}
	generation.Operation, generation.Job = g.output.paths.transferIdentity()
	g.observation.emit(generation)
	if g.tracker != nil {
		g.tracker.SetPhase(PhaseRunning)
	}
	return next.runtime, nil
}

func (g *receiveOperation) demandContent() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.execution.peer.SetDemand(peerset.ContentDemand)
}

func (g *receiveOperation) observeContent(ctx context.Context) {
	if g == nil {
		return
	}
	g.mu.Lock()
	current := g.execution
	g.mu.Unlock()
	if current == nil || current.runtime == nil {
		return
	}
	var now func() time.Time
	if g.runner != nil && g.runner.clock != nil {
		now = g.runner.clock.Now
	}
	observeActiveContent(
		ctx,
		current.paths,
		current.runtime.Stopping,
		current.runtime.LaneSet().ContentActivity,
		now,
	)
}

// observeActiveContent drops path updates once either the task context or the
// active session runtime is stopping. Teardown retires lanes one by one, and
// rechecking after ContentActivity closes the race where a stop retired the
// direct lane under laneSet.mu before the snapshot was read.
func observeActiveContent(
	ctx context.Context,
	paths *receiverContentPaths,
	stopping func() bool,
	readActivity func() []transferlanes.ContentActivity,
	now func() time.Time,
) {
	if ctx == nil || paths == nil || stopping == nil || readActivity == nil || now == nil {
		return
	}
	if ctx.Err() != nil || stopping() {
		return
	}
	activity := readActivity()
	if ctx.Err() != nil || stopping() {
		return
	}
	paths.observeContent(activity, now())
}

func replacementAdmissionCause(failure Failure) error {
	if failure.Code != 0 {
		return Failure{Code: failure.Code, Cause: failure.Cause}
	}
	if failure.Cause != nil {
		return failure.Cause
	}
	return errors.New("replacement content admission failed")
}
