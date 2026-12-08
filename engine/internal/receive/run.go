package receive

import (
	"context"
	"errors"
	"time"

	"github.com/windshare/windshare/connectivity/nativepeer"
	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/connectivity/v2peer/peerset"
	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/downloadmetrics"
	"github.com/windshare/windshare/core/session"
	"github.com/windshare/windshare/core/session/receivercontinuation"

	receiversession "github.com/windshare/windshare/core/session/receiversession"
	"github.com/windshare/windshare/core/transfer"
	transferfault "github.com/windshare/windshare/core/transfer/fault"
	"github.com/windshare/windshare/engine/internal/task"
	"github.com/windshare/windshare/engine/output"
)

const (
	getProgressInterval       = 500 * time.Millisecond
	receiveSleepInhibitReason = "WindShare active download"
)

func runAttempt(ctx context.Context, input preparedRequest, deps Dependencies, retained *getOutputPreparation) (completed task.Completion[Result]) {
	if input.session != nil {
		return runAttachedAttempt(ctx, input, deps, retained)
	}
	a := &runner{receiverRecoveryOptions: deps.Recovery, receiverPeerFactory: deps.PeerFactory, receiverDial: deps.ReceiverDial, getOutputFactory: input.output, control: deps.Control, clock: deps.Clock}
	a.receiveCapacity = deps.Capacity
	a.connectivityCapacity = deps.Connectivity
	a.resolveEndpoints = deps.ResolveEndpoints
	startedAt := a.clock.Now()
	metrics := downloadmetrics.Prepare(a.clock.Now)
	observation := newObservation(deps.Control, deps.Control.Diagnostics.Enabled(), metrics)
	observation.tracker = deps.Tracker
	active := &receiveOperation{runner: a, input: input, observation: observation, metrics: metrics, tracker: deps.Tracker}
	if deps.Tracker != nil {
		deps.Tracker.SetPhase(PhasePreparing)
	}
	var settlement *SettlementInput
	step := stepReady
	defer func() { completed = active.settleAttempt(ctx, settlement, step, startedAt) }()
	if retained.authority == nil {
		*retained, step = a.prepareGetOutput(ctx, input, observation)
		if step != stepReady {
			return
		}
	}
	active.output = *retained
	active.output.contentReady = make(chan struct{})
	active.output.paths = newReceiverContentPaths(observation)
	// A retained output operation proves this capability already authenticated in
	// an earlier attempt of this receive run.
	hasRetainedOperation := active.output.operation != nil && active.output.operation.Valid()
	active.session, step = a.connectGetReceiver(ctx, input, hasRetainedOperation, observation)
	if step != stepReady {
		return
	}
	shareInstance := active.session.runtime.Descriptor().ShareInstance()
	if deps.Tracker != nil {
		deps.Tracker.SetShareInstance(shareInstance)
	}
	observation.emit(GenerationChanged{Current: active.session.runtime.ProtocolSessionID()})
	nativeConfig := nativepeer.Config{Side: nativepeer.SideReceiver, Now: a.clock.Now, Pool: deps.ICEPool}
	if deps.Control.Diagnostics.Enabled() {
		nativeConfig.ObservationCapacity = nativepeer.DefaultObservationCapacity
	}
	native, err := deps.Connectivity.NewNative(nativeConfig)
	if err != nil {
		step = observation.fail(stepLocalFailure, err)
		return
	}
	active.options = receiverPeerOptions{budget: peerset.NewBudget(startedAt), native: native}
	observation.registerNative(active.options.native)
	active.session.runtime.BindDownloadMetrics(metrics)
	active.execution, step = a.prepareGetConnectivity(ctx, input, active.output, active.session.runtime, observation, active.options)
	if step != stepReady {
		return
	}
	active.continuation, err = receivercontinuation.New(ctx, active.session.runtime, active.replace)
	if err != nil {
		step = observation.fail(stepLocalFailure, err)
		return
	}
	active.continuation.BindDownloadMetrics(metrics)
	prepared, prepareStep := a.finishGetTransfer(ctx, input, active.output, active.continuation, active.execution, observation)
	step = prepareStep
	if step != stepReady {
		return
	}
	if deps.Tracker != nil {
		deps.Tracker.SetTransferIdentity(
			prepared.job.ReceiveIntent().OperationID(),
			prepared.job.JobID(),
			prepared.destination,
			prepared.destinationAdjusted,
		)
	}
	active.demandContent()
	result := runWithSleepInhibition(deps.SleepInhibitor, deps.Control.Diagnostics, func() transfer.JobResult {
		return a.runTransferJob(ctx, prepared.job, observation, active.observeContent)
	})
	active.continuation.Close()
	admissionErr := active.execution.admission.Err()
	runtimeErr, connectionErr := receiverTerminationErrors(active.session.runtime, active.session.connection)
	if !active.session.runtime.PathsExhausted() {
		connectionErr = nil
	}
	active.execution.CloseWithReason(getSettlementStopReason(ctx.Err(), admissionErr, runtimeErr, connectionErr))
	var (
		nameAdjustments NameAdjustmentSummary
		retirement      output.OperationRetirement
	)
	if prepared.operation.Control != nil {
		nameAdjustments = prepared.operation.Control.NameAdjustments()
		retirement = prepared.operation.Control.Retirement()
	}
	settlement = &SettlementInput{
		Result:              result,
		AdmissionError:      admissionErr,
		RuntimeError:        runtimeErr,
		ConnectionError:     connectionErr,
		ReplacementError:    active.replacementFailure(),
		ContextError:        ctx.Err(),
		Destination:         prepared.destination,
		DestinationAdjusted: prepared.destinationAdjusted,
		NameAdjustments:     nameAdjustments,
		Retirement:          retirement,
		ShareInstance:       shareInstance,
		Operation:           prepared.job.ReceiveIntent().OperationID(),
		Job:                 prepared.job.JobID(),
	}
	return
}

// Teardown participates in settlement, so recovery advice must include its
// outcome rather than being decided while an attempt still owns resources.
func (active *receiveOperation) settleAttempt(ctx context.Context, settlement *SettlementInput, step stepOutcome, startedAt time.Time) task.Completion[Result] {
	cleanup := active.close()
	elapsed := max(active.runner.clock.Now().Sub(startedAt), 0)
	connectivity := active.metrics.Snapshot(true)
	var shareInstance catalog.ShareInstance
	var admissionErr, peerStop, relayStop error
	if active.execution != nil && active.execution.admission != nil {
		admissionErr = active.execution.admission.Err()
	}
	if active.session != nil {
		if active.session.runtime != nil {
			shareInstance = active.session.runtime.Descriptor().ShareInstance()
		}
		if err := active.session.runtime.Err(); session.PeerStopped(err) {
			peerStop = err
		}
		if active.session.relays.AllRelaysStopped() {
			relayStop = relayset.ErrReceiverShareStopped
		}
	}
	if settlement != nil {
		if settlement.ShareInstance.IsZero() {
			settlement.ShareInstance = shareInstance
		}
		if peerStop != nil {
			settlement.RuntimeError = peerStop
		}
		if relayStop != nil {
			settlement.ConnectionError = errors.Join(settlement.ConnectionError, relayStop)
		}
		settlement.OutputCleanupError = joinOptionalError(settlement.OutputCleanupError, cleanup.output)
		settlement.RuntimeCleanupError = joinOptionalError(settlement.RuntimeCleanupError, cleanup.runtime)
		settlement.Elapsed = elapsed
		settlement.Connectivity = connectivity
		completed, err := Settle(*settlement)
		if err != nil {
			return settleContractError(*settlement, err)
		}
		return completed
	}
	step, failure := enrichPreparationFailure(step, active.observation.failureSnapshot(), preparationFailureEvidence{
		admissionErr:   admissionErr,
		replacementErr: active.replacementFailure(),
		peerStop:       peerStop,
		relayStop:      relayStop,
		contextErr:     ctx.Err(),
	})
	completed := settlePreparationFailure(step, failure, ctx.Err(), cleanup)
	completed.Value.ShareInstance = shareInstance
	completed.Value.Destination = active.input.outDir
	completed.Value.Elapsed = elapsed
	completed.Value.Connectivity = connectivity
	return completed
}

func runWithSleepInhibition(inhibitor SleepInhibitor, sink diagnostics.Sink, fn func() transfer.JobResult) transfer.JobResult {
	if inhibitor == nil {
		return fn()
	}
	release, err := inhibitor.InhibitSleep(receiveSleepInhibitReason)
	if err != nil {
		emitReceiveSleepInhibit(sink, "acquire_failed", "failure", err.Error())
		return fn()
	}
	if release != nil {
		emitReceiveSleepInhibit(sink, "acquired", "", "")
		defer func() {
			release()
			emitReceiveSleepInhibit(sink, "released", "reason", "transfer_finished")
		}()
	}
	return fn()
}

func emitReceiveSleepInhibit(sink diagnostics.Sink, transition, detailKey, detailValue string) {
	if !sink.Enabled() {
		return
	}
	fields := diagnostics.Fields{"transition": diagnostics.Text(transition)}
	if detailKey != "" {
		fields[detailKey] = diagnostics.Text(detailValue)
	}
	sink.Emit(diagnostics.New("receive_sleep_inhibit", fields))
}

func runAttachedAttempt(
	ctx context.Context,
	input preparedRequest,
	deps Dependencies,
	retained *getOutputPreparation,
) (completed task.Completion[Result]) {
	a := &runner{
		getOutputFactory: input.output,
		control:          deps.Control,
		clock:            deps.Clock,
	}
	startedAt := a.clock.Now()
	observation := newObservation(deps.Control, deps.Control.Diagnostics.Enabled(), nil)
	observation.tracker = deps.Tracker
	if deps.Tracker != nil {
		deps.Tracker.SetPhase(PhasePreparing)
	}
	var lease *ContentLease
	var settlement *SettlementInput
	acquireAttempted := false
	step := stepReady
	defer func() {
		completed = finishAttachedAttempt(ctx, a, input, startedAt, lease, acquireAttempted, observation, settlement, step)
	}()

	if retained.authority == nil {
		*retained, step = a.prepareGetOutput(ctx, input, observation)
		if step != stepReady {
			return
		}
	}
	outputPrep := *retained
	outputPrep.contentReady = make(chan struct{})
	outputPrep.paths = newReceiverContentPaths(observation)

	var err error
	acquireAttempted = true
	lease, err = input.session.AcquireContent(ctx, deps.Tracker)
	if err != nil {
		if ctx.Err() != nil {
			step = observation.fail(stepLocalFailure, ctx.Err())
		} else {
			step = observation.fail(stepNetworkFailure, err)
		}
		return
	}
	observation.metrics = lease.Metrics()
	lease.BindPaths(outputPrep.paths)

	attemptCtx, cancelAttempt := context.WithCancel(ctx)
	defer cancelAttempt()
	stopOnSessionClose := context.AfterFunc(lease.Context(), cancelAttempt)
	defer stopOnSessionClose()

	continuation := lease.Continuation()
	runtime := continuation.Runtime()
	shareInstance := runtime.Descriptor().ShareInstance()
	if deps.Tracker != nil {
		deps.Tracker.SetShareInstance(shareInstance)
	}
	observation.session = runtime.ProtocolSessionID()
	observation.paths = outputPrep.paths

	job, operation, destination, adjusted, code := a.buildGetTransferJob(
		attemptCtx, runtime, outputPrep, input.selection, observation, continuation,
	)
	if code != stepReady {
		step = code
		return
	}
	outputPrep.paths.setTransfer(job.ReceiveIntent().OperationID(), job.JobID())
	if deps.Tracker != nil {
		deps.Tracker.SetTransferIdentity(
			job.ReceiveIntent().OperationID(),
			job.JobID(),
			destination,
			adjusted,
		)
	}
	result := runWithSleepInhibition(deps.SleepInhibitor, deps.Control.Diagnostics, func() transfer.JobResult {
		return a.runTransferJob(attemptCtx, job, observation, func(observeCtx context.Context) {
			if path := lease.ObserveContent(observeCtx); path != 0 && deps.Tracker != nil {
				deps.Tracker.SetContentPath(path)
			}
		})
	})
	admissionErr, runtimeErr, connectionErr, replacementErr, _, _ := lease.SettlementErrors()
	var (
		nameAdjustments NameAdjustmentSummary
		retirement      output.OperationRetirement
	)
	if operation.Control != nil {
		nameAdjustments = operation.Control.NameAdjustments()
		retirement = operation.Control.Retirement()
	}
	settlement = &SettlementInput{
		Result:              result,
		AdmissionError:      admissionErr,
		RuntimeError:        runtimeErr,
		ConnectionError:     connectionErr,
		ReplacementError:    replacementErr,
		ContextError:        ctx.Err(),
		Destination:         destination,
		DestinationAdjusted: adjusted,
		NameAdjustments:     nameAdjustments,
		Retirement:          retirement,
		ShareInstance:       shareInstance,
		Operation:           job.ReceiveIntent().OperationID(),
		Job:                 job.JobID(),
	}
	return
}

func finishAttachedAttempt(
	ctx context.Context,
	a *runner,
	input preparedRequest,
	startedAt time.Time,
	lease *ContentLease,
	acquireAttempted bool,
	observation getObservation,
	settlement *SettlementInput,
	step stepOutcome,
) task.Completion[Result] {
	var shareInstance catalog.ShareInstance
	var admissionErr, replacementErr, peerStop, relayStop error
	if lease != nil {
		if cont := lease.Continuation(); cont != nil {
			if rt := cont.Runtime(); rt != nil {
				shareInstance = rt.Descriptor().ShareInstance()
			}
		}
		admissionErr, _, _, replacementErr, peerStop, relayStop = lease.SettlementErrors()
		lease.Release()
	} else if acquireAttempted && ctx.Err() == nil {
		replacementErr = input.session.replacementFailure()
	}
	if shareInstance.IsZero() && input.session != nil {
		shareInstance = input.session.Snapshot().ShareInstance
	}
	cleanup := observation.cleanupFailures()
	observation.complete()
	elapsed := max(a.clock.Now().Sub(startedAt), 0)
	connectivity := input.session.MetricsSnapshot(true)
	if settlement != nil {
		if settlement.ShareInstance.IsZero() {
			settlement.ShareInstance = shareInstance
		}
		if peerStop != nil {
			settlement.RuntimeError = peerStop
		}
		if relayStop != nil {
			settlement.ConnectionError = errors.Join(settlement.ConnectionError, relayStop)
		}
		settlement.OutputCleanupError = joinOptionalError(settlement.OutputCleanupError, cleanup.output)
		settlement.RuntimeCleanupError = joinOptionalError(settlement.RuntimeCleanupError, cleanup.runtime)
		settlement.Elapsed = elapsed
		settlement.Connectivity = connectivity
		settled, err := Settle(*settlement)
		if err != nil {
			return settleContractError(*settlement, err)
		}
		return settled
	}
	step, failure := enrichPreparationFailure(step, observation.failureSnapshot(), preparationFailureEvidence{
		admissionErr:   admissionErr,
		replacementErr: replacementErr,
		peerStop:       peerStop,
		relayStop:      relayStop,
		contextErr:     ctx.Err(),
	})
	completed := settlePreparationFailure(step, failure, ctx.Err(), cleanup)
	completed.Value.ShareInstance = shareInstance
	completed.Value.Destination = input.outDir
	completed.Value.Elapsed = elapsed
	completed.Value.Connectivity = connectivity
	return completed
}

func (a *runner) runTransferJob(ctx context.Context, job *transfer.TransferJob, observation getObservation, observeContent func(context.Context)) transfer.JobResult {
	snapshots := job.ProgressSnapshots()
	result := make(chan transfer.JobResult, 1)
	go func() { result <- job.Run(ctx) }()
	operation, jobID := job.ReceiveIntent().OperationID(), job.JobID()
	observation.progress(a.clock.Now(), operation, jobID, job.Progress(), true)
	ticker := a.clock.NewTicker(getProgressInterval)
	defer ticker.Stop()
	for {
		select {
		case completed := <-result:
			if snapshots != nil {
				for range snapshots {
					if observeContent != nil {
						observeContent(ctx)
					}
				}
			}
			observation.progress(a.clock.Now(), operation, jobID, completed.Progress, true)
			return completed
		case snap, ok := <-snapshots:
			if !ok {
				snapshots = nil
				continue
			}
			if observeContent != nil {
				observeContent(ctx)
			}
			if observation.tracker != nil {
				var conn downloadmetrics.Snapshot
				if observation.metrics != nil {
					conn = observation.metrics.Snapshot(false)
				}
				observation.tracker.UpdateProgress(a.clock.Now(), snap, conn, false)
			}
		case <-ticker.C():
			observation.progress(a.clock.Now(), operation, jobID, job.Progress(), false)
		}
	}
}
func receiverTerminationErrors(runtime *receiversession.Runtime, connection relayset.ReceiverConnection) (runtimeErr, connectionErr error) {
	if runtime != nil {
		runtimeErr = runtime.Err()
	}
	if connection != nil {
		connectionErr = connection.Err()
	}
	return
}
func joinOptionalError(first, second error) error {
	switch {
	case first == nil:
		return second
	case second == nil:
		return first
	default:
		return errors.Join(first, second)
	}
}

func getSettlementStopReason(contextErr, admissionErr, runtimeErr, connectionErr error) ReceiverLocalStopReason {
	switch {
	case contextErr != nil:
		return ReceiverLocalStopCaller
	case admissionErr != nil:
		return ReceiverLocalStopOutputAdmission
	case runtimeErr != nil || connectionErr != nil:
		return ReceiverLocalStopRuntimeSessionFailure
	default:
		return ReceiverLocalStopNormalCompletion
	}
}

func settleContractError(settlement SettlementInput, err error) task.Completion[Result] {
	combinedCleanup := cleanupErrors{
		output:  settlement.OutputCleanupError,
		runtime: settlement.RuntimeCleanupError,
	}
	cleanupErr := combinedCleanup.combined()
	return task.Completion[Result]{
		Outcome:      task.OutcomeFailed,
		FailureClass: task.FailureLocal,
		Err:          errors.Join(Failure{Cause: err}, settlement.diagnosticCauses()),
		CleanupError: cleanupErr,
		CleanupClass: localCleanupClass(cleanupErr),
		Value: Result{
			CleanupScope: combinedCleanup.scope(),
			Recovery:     RecoveryOutcome{Reason: RecoveryContractFailure},
		},
	}
}

type preparationFailureEvidence struct {
	admissionErr   error
	replacementErr error
	peerStop       error
	relayStop      error
	contextErr     error
}

// enrichPreparationFailure merges session-owned replacement, share-stop, and
// p2p-only admission evidence into a preparation failure so standalone and
// attached attempts settle network causes identically without masking local
// output, usage, or caller-cancellation outcomes.
func enrichPreparationFailure(
	step stepOutcome,
	failure Failure,
	evidence preparationFailureEvidence,
) (stepOutcome, Failure) {
	primaryCause := failure.Cause
	failure.Cause = errors.Join(
		failure.Cause,
		evidence.admissionErr,
		evidence.replacementErr,
		evidence.peerStop,
		evidence.relayStop,
	)
	if step == stepInvalidRequest || step == stepSourceDrift || failure.Fault.SourceChanged() ||
		failure.Code != 0 || failure.Local != LocalFailureNone || failure.Destination != "" {
		return step, failure
	}
	if evidence.replacementErr != nil {
		if boundary, ok := errors.AsType[*transferfault.BoundaryError](primaryCause); ok &&
			boundary != nil && IsTerminalSessionTransportFault(boundary.Fault()) {
			failure.Fault = boundary.Fault()
			failure.ReplacementCause = evidence.replacementErr
			return stepNetworkFailure, failure
		}
		// In attached mode, Session teardown cancels attemptCtx when replacement
		// fails. Project ReplacementCause under a terminal SessionTransport fault
		// so engine.DescribeFailure applies classifyReplacementCause's allowlist
		// instead of misreporting caller cancellation.
		if evidence.contextErr == nil && errors.Is(primaryCause, context.Canceled) {
			if sessionTransport, err := transferfault.NewSession(
				transferfault.ScopeSessionTerminal,
				transferfault.SessionTransport,
			); err == nil {
				failure.Fault = sessionTransport
				failure.ReplacementCause = evidence.replacementErr
				return stepNetworkFailure, failure
			}
		}
	}
	if evidence.contextErr == nil &&
		errors.Is(evidence.admissionErr, errReceiverP2PPathUnavailable) &&
		!isLocalOutputCause(primaryCause) {
		step = stepNetworkFailure
		if shareStopSource(failure.Cause, failure.ReplacementCause) == ShareStopUnconfirmed {
			failure.Code = FailurePeerStopped
		}
	}
	return step, failure
}
