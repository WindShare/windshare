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

func runAttempt(ctx context.Context, input preparedRequest, deps Dependencies, retained *getOutputPreparation) (outcome attemptOutcome) {
	if input.session != nil {
		return runAttachedAttempt(ctx, input, deps, retained)
	}
	a := deps.newRunner(input.output)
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
	var recovery *getReceiverRecovery
	defer func() {
		outcome = active.finishAttempt(ctx, settlement, step, startedAt)
		if recovery != nil && (settlement == nil || !completedDirectTreeResult(settlement.Result)) {
			outcome.cooldowns = recovery.owner.Cooldowns(recovery.config)
		}
	}()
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
	recovery, step = a.prepareReceiverRecovery(input, observation, nil)
	if step != stepReady {
		return
	}
	active.session, step = recovery.join(ctx, hasRetainedOperation)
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
func (active *receiveOperation) finishAttempt(ctx context.Context, settlement *SettlementInput, step stepOutcome, startedAt time.Time) attemptOutcome {
	cleanup := active.close()
	elapsed := max(active.runner.clock.Now().Sub(startedAt), 0)
	connectivity := active.metrics.Snapshot(true)
	var shareInstance catalog.ShareInstance
	var admissionErr error
	if active.execution != nil && active.execution.admission != nil {
		admissionErr = active.execution.admission.Err()
	}
	if active.session != nil && active.session.runtime != nil {
		shareInstance = active.session.runtime.Descriptor().ShareInstance()
	}
	peerStop, relayStop := active.session.shareStopErrors()
	return buildAttemptOutcome(
		settlement,
		step,
		active.observation.failureSnapshot(),
		preparationFailureEvidence{
			admissionErr:   admissionErr,
			replacementErr: active.replacementFailure(),
			peerStop:       peerStop,
			relayStop:      relayStop,
			contextErr:     ctx.Err(),
		},
		cleanup,
		shareInstance,
		active.input.outDir,
		elapsed,
		connectivity,
	)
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
) (outcome attemptOutcome) {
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
		outcome = finishAttachedAttempt(ctx, a, input, startedAt, lease, acquireAttempted, observation, settlement, step)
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
) attemptOutcome {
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
	// Attached downloads leave Connectivity zero (Final == false) rather than
	// sharing a session-scoped downloadmetrics.Metrics across downloads and previews.
	return buildAttemptOutcome(
		settlement,
		step,
		observation.failureSnapshot(),
		preparationFailureEvidence{
			admissionErr:   admissionErr,
			replacementErr: replacementErr,
			peerStop:       peerStop,
			relayStop:      relayStop,
			contextErr:     ctx.Err(),
		},
		cleanup,
		shareInstance,
		input.outDir,
		elapsed,
		downloadmetrics.Snapshot{},
	)
}

func buildAttemptOutcome(
	settlement *SettlementInput,
	step stepOutcome,
	failureSnapshot Failure,
	evidence preparationFailureEvidence,
	cleanup cleanupErrors,
	shareInstance catalog.ShareInstance,
	destination string,
	elapsed time.Duration,
	connectivity downloadmetrics.Snapshot,
) attemptOutcome {
	if settlement != nil {
		if settlement.ShareInstance.IsZero() {
			settlement.ShareInstance = shareInstance
		}
		if evidence.peerStop != nil {
			settlement.RuntimeError = evidence.peerStop
		}
		if evidence.relayStop != nil {
			settlement.ConnectionError = errors.Join(settlement.ConnectionError, evidence.relayStop)
		}
		settlement.OutputCleanupError = joinOptionalError(settlement.OutputCleanupError, cleanup.output)
		settlement.RuntimeCleanupError = joinOptionalError(settlement.RuntimeCleanupError, cleanup.runtime)
		settlement.Elapsed = elapsed
		settlement.Connectivity = connectivity
		return transferAttemptOutcome(*settlement)
	}
	step, failure := enrichPreparationFailure(step, failureSnapshot, evidence)
	return preparationAttemptOutcome(preparationOutcome{
		step:          step,
		failure:       failure,
		contextErr:    evidence.contextErr,
		cleanup:       cleanup,
		shareInstance: shareInstance,
		destination:   destination,
		elapsed:       elapsed,
		connectivity:  connectivity,
	})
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

type attemptOutcomeKind uint8

const (
	attemptOutcomeUnset attemptOutcomeKind = iota
	attemptOutcomeTransfer
	attemptOutcomePreparation
)

type preparationOutcome struct {
	step          stepOutcome
	failure       Failure
	contextErr    error
	cleanup       cleanupErrors
	shareInstance catalog.ShareInstance
	destination   string
	elapsed       time.Duration
	connectivity  downloadmetrics.Snapshot
}

// attemptOutcome carries the unsettled evidence collected by one standalone or
// attached attempt so runOperation owns a single authoritative settlement pass
// across auto/manual Discard, Authority.Close, and interactive retries.
type attemptOutcome struct {
	cooldowns   relayset.ReceiverCooldowns
	kind        attemptOutcomeKind
	transfer    SettlementInput
	preparation preparationOutcome
}

func (outcome attemptOutcome) initialJoinTimedOut() bool {
	return outcome.kind == attemptOutcomePreparation && outcome.preparation.step == stepNetworkFailure &&
		outcome.preparation.shareInstance.IsZero() && errors.Is(outcome.preparation.failure.Cause, relayset.ErrReceiverUnavailable)
}

func transferAttemptOutcome(input SettlementInput) attemptOutcome {
	return attemptOutcome{kind: attemptOutcomeTransfer, transfer: input}
}

func preparationAttemptOutcome(prep preparationOutcome) attemptOutcome {
	return attemptOutcome{kind: attemptOutcomePreparation, preparation: prep}
}

func (outcome attemptOutcome) runtimeCleanupError() error {
	switch outcome.kind {
	case attemptOutcomeTransfer:
		return outcome.transfer.RuntimeCleanupError
	case attemptOutcomePreparation:
		return outcome.preparation.cleanup.runtime
	default:
		return nil
	}
}

type settlementExtraCleanup struct {
	output          error
	priorRuntime    error
	trailingRuntime error
}

func (outcome attemptOutcome) settle(extra settlementExtraCleanup) task.Completion[Result] {
	switch outcome.kind {
	case attemptOutcomeTransfer:
		input := outcome.transfer
		input.OutputCleanupError = joinOptionalError(input.OutputCleanupError, extra.output)
		input.RuntimeCleanupError = joinOptionalError(
			extra.priorRuntime,
			joinOptionalError(input.RuntimeCleanupError, extra.trailingRuntime),
		)
		completed, err := Settle(input)
		if err != nil {
			return settleContractError(input, err)
		}
		return completed
	case attemptOutcomePreparation:
		prep := outcome.preparation
		cleanup := cleanupErrors{
			output: joinOptionalError(prep.cleanup.output, extra.output),
			runtime: joinOptionalError(
				extra.priorRuntime,
				joinOptionalError(prep.cleanup.runtime, extra.trailingRuntime),
			),
		}
		completed := settlePreparationFailure(prep.step, prep.failure, prep.contextErr, cleanup)
		completed.Value.ShareInstance = prep.shareInstance
		completed.Value.Destination = prep.destination
		completed.Value.Elapsed = prep.elapsed
		completed.Value.Connectivity = prep.connectivity
		return completed
	default:
		cleanup := cleanupErrors{
			output:  extra.output,
			runtime: joinOptionalError(extra.priorRuntime, extra.trailingRuntime),
		}
		cleanupErr := cleanup.combined()
		rec := RecoveryOutcome{}
		if extra.output != nil {
			rec = rec.WithInspectionRequired()
		}
		return task.Completion[Result]{
			Outcome:      task.OutcomeFailed,
			FailureClass: task.FailureLocal,
			Err:          ErrInvalidResult,
			CleanupError: cleanupErr,
			CleanupClass: localCleanupClass(cleanupErr),
			Value: Result{
				CleanupScope: cleanup.scope(),
				Recovery:     rec,
			},
		}
	}
}

func settleContractError(settlement SettlementInput, err error) task.Completion[Result] {
	combinedCleanup := cleanupErrors{
		output:  settlement.OutputCleanupError,
		runtime: settlement.RuntimeCleanupError,
	}
	cleanupErr := combinedCleanup.combined()
	rec := RecoveryOutcome{Reason: RecoveryContractFailure}
	if settlement.OutputCleanupError != nil {
		rec = rec.WithInspectionRequired()
	}
	return task.Completion[Result]{
		Outcome:      task.OutcomeFailed,
		FailureClass: task.FailureLocal,
		Err:          errors.Join(Failure{Cause: err}, settlement.diagnosticCauses()),
		CleanupError: cleanupErr,
		CleanupClass: localCleanupClass(cleanupErr),
		Value: Result{
			CleanupScope:        combinedCleanup.scope(),
			Recovery:            rec,
			ShareInstance:       settlement.ShareInstance,
			Operation:           settlement.Operation,
			Job:                 settlement.Job,
			Destination:         settlement.Destination,
			DestinationAdjusted: settlement.DestinationAdjusted,
			Elapsed:             settlement.Elapsed,
			Connectivity:        settlement.Connectivity,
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
