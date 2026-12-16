package receive

import (
	"context"
	"time"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/session/protocolsession"
	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/core/transfer/revisionwait"
)

const previewCapacityBudget = 2 * time.Second

type previewRetry struct {
	source previewSource
	file   catalog.FileID
	signal *revisionwait.CapacitySignal
}

func (source previewSource) retryAfterCapacity(
	ctx context.Context, request FilePreviewRequest, before protocolsession.ProtocolSessionID, signal *revisionwait.CapacitySignal,
) (transfer.OpenedRevision, error) {
	current := source.reader.ProtocolSessionID()
	owner := signal.ProtocolSession()
	if owner != before && owner != current {
		return transfer.OpenedRevision{}, signal
	}
	retry := previewRetry{source: source, file: request.FileID, signal: signal}
	if request.Mode == FilePreviewAutoPhoto {
		retry.trace("defer")
		return transfer.OpenedRevision{}, ErrPreviewAutoDeferred
	}
	if current != owner && !current.IsZero() {
		retry.trace("session_replaced")
		return retry.open(ctx)
	}
	if signal.RetryAfter() >= previewCapacityBudget {
		retry.trace("budget_exceeded")
		return transfer.OpenedRevision{}, signal
	}
	return retry.run(ctx)
}

func (retry previewRetry) run(ctx context.Context) (transfer.OpenedRevision, error) {
	owner := retry.signal.ProtocolSession()
	reader := retry.source.reader
	waiter, err := revisionwait.NewWaiter(revisionwait.Config{
		WaitBudget: previewCapacityBudget, WatchSession: reader.WaitSessionChange,
	})
	if err != nil {
		return transfer.OpenedRevision{}, err
	}
	defer waiter.Stop(nil)

	// The priority window spans both attempts, but a slow OPEN or the response
	// body must never keep downloads waiting beyond the capacity budget.
	turn, yield := context.WithTimeout(ctx, previewCapacityBudget)
	defer yield()
	release := reader.PrioritizeRevisionRetry(turn, owner)
	if err := retry.wait(ctx, waiter, nil); err != nil {
		return transfer.OpenedRevision{}, err
	}
	if reader.ProtocolSessionID() != owner {
		yield()
		retry.trace("session_replaced")
		return retry.open(ctx)
	}

	// The sender frees a slot before its acknowledgement reaches us. Probe at
	// RetryAfter even if cleanup is still pending. Evidence already available
	// now belongs to this probe and cannot justify another one.
	select {
	case result := <-release:
		if result == revisionwait.ReleaseConfirmed {
			retry.trace("release_confirmed")
		} else {
			retry.trace("release_unconfirmed")
		}
		release = nil
	default:
	}
	opened, err := retry.open(ctx)
	next, busy := revisionwait.MatchCapacitySignal(err)
	if !busy || release == nil || turn.Err() != nil || next.ProtocolSession() != owner {
		return opened, err
	}

	// A second denial sets a new minimum. Keep the original waiter active so
	// the backoff, intervening RPC and late confirmation share one deadline.
	retry.signal = next
	if reader.ProtocolSessionID() == owner {
		if err := retry.wait(ctx, waiter, release); err != nil {
			return transfer.OpenedRevision{}, err
		}
	}
	if reader.ProtocolSessionID() != owner {
		yield()
		retry.trace("session_replaced")
	}
	return retry.open(ctx)
}

func (retry previewRetry) wait(ctx context.Context, waiter *revisionwait.Waiter, release <-chan revisionwait.ReleaseOutcome) error {
	if release == nil {
		retry.trace("backoff")
	} else {
		retry.trace("wait_release")
	}
	outcome, err := waiter.WaitInteractive(ctx, retry.signal, release, func(event revisionwait.Trace) {
		switch event.Stage {
		case revisionwait.TraceReleaseConfirmed:
			retry.trace("release_confirmed")
		case revisionwait.TraceReleaseUnconfirmed:
			retry.trace("release_unconfirmed")
		case revisionwait.TraceWaitCanceled:
			retry.trace("canceled")
		case revisionwait.TraceSessionEnded:
			retry.trace("session_ended")
		}
	})
	switch outcome {
	case revisionwait.WaitBudgetPaused:
		retry.trace("budget_exceeded")
		return retry.signal
	case revisionwait.WaitReleaseUnconfirmed:
		return retry.signal
	default:
		return err
	}
}

func (retry previewRetry) open(ctx context.Context) (transfer.OpenedRevision, error) {
	opened, err := retry.source.reader.OpenRevision(ctx, retry.file)
	if err == nil {
		retry.trace("retry_succeeded")
	} else {
		retry.trace("retry_failed")
	}
	return opened, err
}

func (retry previewRetry) trace(decision string) {
	if !retry.source.diagnostics.Enabled() {
		return
	}
	owner := retry.signal.ProtocolSession()
	retry.source.diagnostics.Emit(diagnostics.New("receive_preview_capacity", diagnostics.Fields{
		"file_id": diagnostics.Identity(retry.file.Bytes()), "decision": diagnostics.Text(decision),
		"hint_ms": diagnostics.Millis(retry.signal.RetryAfter()),
	}).Correlate(diagnostics.Fields{
		"protocol_session_id":   diagnostics.Identity(owner[:]),
		"protocol_operation_id": diagnostics.Uint(retry.signal.ProtocolOperation().Uint64()),
	}))
}
