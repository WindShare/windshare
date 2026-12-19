package transfer

import (
	"context"
	"time"

	"github.com/windshare/windshare/core/session/protocolsession"
	"github.com/windshare/windshare/core/transfer/fault"
	"github.com/windshare/windshare/core/transfer/revisionwait"
)

// openSelectedRevision opens and validates a file revision. When it returns a
// non-nil error alongside a non-zero OpenedRevision.Handle, the caller owns
// releasing that handle (via rejectFileAdmission) so outcome counters and
// lifecycle traces update before revision cleanup runs.
func (r *jobRun) openSelectedRevision(ctx context.Context, plan plannedFile) (OpenedRevision, FailureStage, error) {
	attempt := revisionOpenAttempt{run: r, plan: plan}
	for {
		beforeSession := r.prepareRevisionOpen(ctx, plan)
		opened, rawOpenErr := r.job.revisions.OpenRevision(ctx, plan.file)
		if deferred, ok := revisionwait.MatchDownloadDeferred(rawOpenErr); ok && opened.Handle.IsZero() {
			r.job.trace(TransferLifecycleTrace{
				Stage: TransferRevisionOpenDeferred, ProtocolSessionID: deferred.Signal.ProtocolSession(),
				CapacityOperationID: deferred.Signal.ProtocolOperation(), OutputSessionID: r.output.SessionID(),
				FileID: plan.file, FileSelection: plan.selectionDecision,
			})
			if err := deferred.Wait(ctx); err != nil {
				attempt.finishWait(ctx, err)
				return OpenedRevision{}, FailureRevisionOpen, fault.FromCancellation(ctx, err)
			}
			continue
		}
		signal, capacityBusy := revisionwait.MatchCapacitySignal(rawOpenErr)
		if capacityBusy {
			retry, err := attempt.waitForCapacity(ctx, beforeSession, opened, signal)
			if retry {
				r.constrainRevisionReleases(plan, beforeSession, signal)
				continue
			}
			return OpenedRevision{Handle: opened.Handle}, FailureRevisionOpen, err
		}
		attempt.finishWait(ctx, rawOpenErr)
		return r.admitOpenedRevision(ctx, plan, opened, rawOpenErr)
	}
}

type revisionOpenAttempt struct {
	run    *jobRun
	plan   plannedFile
	waited bool
}

func (attempt *revisionOpenAttempt) traceFunc() func(revisionwait.Trace) {
	return func(event revisionwait.Trace) {
		attempt.run.traceRevisionWait(attempt.plan, event)
	}
}

func (attempt *revisionOpenAttempt) waitForCapacity(
	ctx context.Context,
	beforeSession protocolsession.ProtocolSessionID,
	opened OpenedRevision,
	signal *revisionwait.CapacitySignal,
) (bool, error) {
	superseded, err := attempt.checkCapacityContract(beforeSession, opened, signal)
	if err != nil {
		attempt.stopWait()
		return false, err
	}
	if superseded {
		if cause := context.Cause(ctx); cause != nil {
			attempt.finishWait(ctx, cause)
			return false, fault.FromCancellation(ctx, cause)
		}
		return true, nil
	}
	attempt.waited = true
	outcome, err := attempt.run.job.revisionWait.Wait(
		ctx, signal, attempt.run.job.progress.setRevisionWait, attempt.traceFunc(),
	)
	return attempt.classifyWaitOutcome(ctx, outcome, err)
}

func (attempt *revisionOpenAttempt) checkCapacityContract(
	beforeSession protocolsession.ProtocolSessionID,
	opened OpenedRevision,
	signal *revisionwait.CapacitySignal,
) (bool, error) {
	run := attempt.run
	if !opened.Handle.IsZero() {
		// A capacity denial cannot grant a capability; openSelectedRevision returns
		// the handle so admission rejection retires it after recording diagnostics
		// and any fallback settlement.
		return false, fault.DependencyContract(ErrRevisionIdentity)
	}
	if run.job.revisionWait == nil {
		return false, fault.DependencyContract(ErrRevisionWaitUnavailable)
	}
	sessionID := run.job.protocolSessionID()
	if !sessionID.IsZero() && signal.ProtocolSession() != sessionID {
		// Concurrent discovery can replace beforeSession just after this RPC returns
		// a capacity denial for that prior generation. Retry immediately on the fresh
		// session while keeping foreign signals fail-closed.
		if !beforeSession.IsZero() && signal.ProtocolSession() == beforeSession {
			return true, nil
		}
		return false, fault.DependencyContract(ErrRevisionIdentity)
	}
	return false, nil
}

func (attempt *revisionOpenAttempt) classifyWaitOutcome(
	ctx context.Context,
	outcome revisionwait.WaitOutcome,
	err error,
) (bool, error) {
	switch outcome {
	case revisionwait.WaitRetry:
		return true, nil
	case revisionwait.WaitBudgetPaused:
		attempt.waited = false
		return false, resourceBudgetFailure(err)
	case revisionwait.WaitCanceled:
		attempt.waited = false
		return false, fault.FromCancellation(ctx, err)
	case revisionwait.WaitSessionEnded:
		attempt.waited = false
		if fault.IsCancellation(ctx, err) {
			return false, fault.FromCancellation(ctx, err)
		}
		return false, sessionTransportFailure(err)
	default:
		attempt.stopWait()
		return false, fault.DependencyContract(err)
	}
}

func (attempt *revisionOpenAttempt) finishWait(ctx context.Context, openErr error) {
	if !attempt.waited {
		return
	}
	attempt.waited = false
	observe := attempt.run.job.progress.setRevisionWait
	if openErr == nil {
		attempt.run.job.revisionWait.Succeed(observe, attempt.traceFunc())
		return
	}
	if cause := context.Cause(ctx); cause != nil {
		// The retry RPC observed cancellation, so it is neither a successful
		// admission nor a scheduler stop even though progress must be cleared.
		attempt.run.job.revisionWait.Cancel(cause, observe, attempt.traceFunc())
		return
	}
	attempt.run.job.revisionWait.Stop(observe)
}

func (attempt *revisionOpenAttempt) stopWait() {
	if !attempt.waited {
		return
	}
	attempt.waited = false
	attempt.run.job.revisionWait.Stop(attempt.run.job.progress.setRevisionWait)
}

func (r *jobRun) admitOpenedRevision(
	ctx context.Context, plan plannedFile, opened OpenedRevision, rawOpenErr error,
) (OpenedRevision, FailureStage, error) {
	if err := normalizeSourceBoundary(ctx, rawOpenErr); err != nil {
		return OpenedRevision{Handle: opened.Handle}, FailureRevisionOpen, err
	}
	if err := validateOpenedPlanFile(r.job.share, plan.file, plan.expectedSize, plan.modified, opened); err != nil {
		return OpenedRevision{Handle: opened.Handle}, FailureRevisionIdentity, normalizeSourceBoundary(ctx, err)
	}
	return opened, 0, nil
}

func (r *jobRun) prepareRevisionOpen(ctx context.Context, plan plannedFile) protocolsession.ProtocolSessionID {
	q := &r.revisionReleases
	session := r.job.protocolSessionID()
	if wait := r.job.revisionWait; wait != nil && q.HasPending(session) && !wait.CanAffordMaxBackoff(ctx) {
		// Once the sender denies OPEN we must honor its hint, even if our own
		// release freed the last slot. Avoid that race before spending the budget.
		q.CollectReady(r.recordRevisionCleanupFailure)
		if q.HasPending(session) {
			r.job.trace(TransferLifecycleTrace{
				Stage: TransferRevisionReleaseBudgetGuard, ProtocolSessionID: session,
				OutputSessionID: r.output.SessionID(), FileID: plan.file, FileSelection: plan.selectionDecision,
			})
			q.AwaitSession(session, r.recordRevisionCleanupFailure)
		}
	}
	// Cleanup finished while yielding did not overlap this OPEN. Count only
	// releases still pending here, including ones that finish during RetryAfter.
	q.CollectReady(r.recordRevisionCleanupFailure)
	return r.job.protocolSessionID()
}

func (r *jobRun) constrainRevisionReleases(plan plannedFile, before protocolsession.ProtocolSessionID, signal *revisionwait.CapacitySignal) {
	q := &r.revisionReleases
	if !q.Constrain(before, r.job.protocolSessionID(), signal) {
		return
	}
	r.job.trace(TransferLifecycleTrace{
		Stage: TransferRevisionReleaseSerialized, ProtocolSessionID: signal.ProtocolSession(),
		OutputSessionID: r.output.SessionID(), FileID: plan.file, FileSelection: plan.selectionDecision,
		CapacityOperationID: signal.ProtocolOperation(),
	})
	q.AwaitSession(before, r.recordRevisionCleanupFailure)
}

func (r *jobRun) drainRevisionReleases() {
	r.revisionReleases.Drain(r.recordRevisionCleanupFailure)
}

func (j *TransferJob) revisionSessionID(handle RevisionHandle) protocolsession.ProtocolSessionID {
	if j.session == nil {
		return protocolsession.ProtocolSessionID{}
	}
	return j.session.RevisionSessionID(handle)
}

// Only a validated output settlement allows the next OPEN to overlap cleanup.
// Rejected attempts and readmission still give up their handle synchronously.
func (r *jobRun) releaseAfterSettlement(ctx context.Context, plan plannedFile, handle RevisionHandle) {
	q := &r.revisionReleases
	session := r.job.revisionSessionID(handle)
	mode := q.NextRelease(session)
	if mode == revisionwait.Inline {
		r.releaseRevisionSync(ctx, plan, handle, session)
		return
	}
	var returnSlot func()
	if r.job.session != nil {
		returnSlot = r.job.session.TryReserveReleaseOverlap(session)
		if returnSlot == nil {
			r.job.trace(TransferLifecycleTrace{
				Stage: TransferRevisionReleaseSessionGuard, ProtocolSessionID: session,
				OutputSessionID: r.output.SessionID(), FileID: plan.file, FileSelection: plan.selectionDecision,
			})
			r.releaseRevisionSync(ctx, plan, handle, session)
			return
		}
	}
	if mode == revisionwait.ResumeBackground {
		r.job.trace(TransferLifecycleTrace{
			Stage: TransferRevisionReleasePipelined, ProtocolSessionID: session,
			OutputSessionID: r.output.SessionID(), FileID: plan.file, FileSelection: plan.selectionDecision,
		})
	}
	q.Start(session, func() *RevisionCleanupFailure {
		if returnSlot != nil {
			defer returnSlot()
		}
		return r.executeRevisionRelease(ctx, plan, handle, session)
	}, r.recordRevisionCleanupFailure)
}

func (r *jobRun) releaseRevision(ctx context.Context, plan plannedFile, handle RevisionHandle) {
	r.releaseRevisionSync(ctx, plan, handle, r.job.revisionSessionID(handle))
}

func (r *jobRun) releaseRevisionSync(ctx context.Context, plan plannedFile, handle RevisionHandle, session protocolsession.ProtocolSessionID) {
	if failure := r.executeRevisionRelease(ctx, plan, handle, session); failure != nil {
		// Start urgent cleanup immediately, but never let its diagnostic jump
		// ahead of an earlier file still awaiting confirmation.
		r.drainRevisionReleases()
		r.recordRevisionCleanupFailure(*failure)
	}
}

func (r *jobRun) executeRevisionRelease(ctx context.Context, plan plannedFile, handle RevisionHandle, session protocolsession.ProtocolSessionID) *RevisionCleanupFailure {
	parent := r.callerCtx
	if parent == nil {
		parent = ctx
	}
	releaseCtx, cancel := r.job.newRevisionReleaseContext(parent)
	err := r.job.revisions.ReleaseRevision(releaseCtx, handle)
	if err != nil {
		err = normalizeSourceBoundary(releaseCtx, err)
	}
	cancel()
	r.job.trace(TransferLifecycleTrace{
		Stage: TransferRevisionCleanupSettled, ProtocolSessionID: session,
		OutputSessionID: r.output.SessionID(), FileID: plan.file, FileSelection: plan.selectionDecision,
		Fault: fault.FaultOf(err), Interruption: closedInterruption(err), Failed: err != nil,
	})
	if err == nil {
		return nil
	}
	return &RevisionCleanupFailure{
		FileID: plan.file, Path: plan.failurePath(), Cause: fault.CauseOf(err),
		Fault: fault.FaultOf(err), Interruption: closedInterruption(err),
	}
}

// Unlike local output settlement (which strips cancellation to protect durable
// checkpoints), remote lease release follows the outer caller context so a
// canceled run relinquishes local ownership without stalling on remote RPCs,
// while internal discovery failures against a live session still send a bounded
// RELEASE_LEASE without fabricating TransferInterruptionCanceled.
// Stripping parent cancel causes keeps custom caller or sibling causes from
// being misattributed to revision cleanup diagnostics without duplicating
// parent's deadline timer.
func (j *TransferJob) newRevisionReleaseContext(parent context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(withoutCancelCause(parent), j.settlementTimeout)
}

// standardCauseContext forwards parent's lifetime, deadline, and values while
// shielding context.Cause from parent's custom CancelCauseFunc error via
// context.WithoutCancel's Value filtering.
type standardCauseContext struct {
	parent context.Context
	values context.Context
}

func withoutCancelCause(parent context.Context) context.Context {
	if parent == nil {
		return context.Background()
	}
	return standardCauseContext{
		parent: parent,
		values: context.WithoutCancel(parent),
	}
}

func (c standardCauseContext) Deadline() (time.Time, bool)    { return c.parent.Deadline() }
func (c standardCauseContext) Done() <-chan struct{}          { return c.parent.Done() }
func (c standardCauseContext) Err() error                     { return c.parent.Err() }
func (c standardCauseContext) Value(key any) any              { return c.values.Value(key) }
func (c standardCauseContext) AfterFunc(f func()) func() bool { return context.AfterFunc(c.parent, f) }
