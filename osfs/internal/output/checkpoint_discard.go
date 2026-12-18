package output

import (
	"context"
	"errors"
	"io/fs"

	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/osfs/internal/containerfs"
)

func (h taskHeader) checkpoint() transfer.Checkpoint {
	return transfer.Checkpoint{
		Operation: h.Intent.OperationID(),
		Instance:  h.Intent.ShareInstance(),
		Scope:     h.RecoveryScope,
	}
}

// DiscardMatching never materializes a missing destination or consumes an
// admission reservation. A caller's live operation has its own settlement.
func (a *Authority) DiscardMatching(ctx context.Context, match transfer.RecoveryMatch, report func(transfer.CheckpointDiscard)) error {
	if a == nil || ctx == nil || match == nil || report == nil {
		return transfer.ErrInvalidOutputBinding
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed || a.stage == stageConstructed {
		return transfer.ErrInvalidOutputBinding
	}
	if a.root == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	candidates, err := a.matchingCheckpointsLocked(ctx, match)
	if err != nil {
		return DiagnoseFailure(FailureLookup, err)
	}
	for _, checkpoint := range candidates {
		if err := ctx.Err(); err != nil {
			return err
		}
		report(a.discardCheckpointLocked(ctx, checkpoint, match))
	}
	return nil
}

func (a *Authority) matchingCheckpointsLocked(ctx context.Context, match transfer.RecoveryMatch) (candidates []transfer.Checkpoint, err error) {
	lock, err := containerfs.AcquireDirLock(a.root)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, lock.Close()) }()
	dir, err := containerfs.OpenChildDir(a.root, ControlDirName)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, dir.Close()) }()
	err = a.scanOperationHeadersLocked(ctx, dir, "discard_matching", FailureLookup, func(header taskHeader) {
		checkpoint := header.checkpoint()
		if a.operation != nil && a.operation.intent.OperationID() == checkpoint.Operation {
			return
		}
		if match(checkpoint) {
			candidates = append(candidates, checkpoint)
		}
	})
	return candidates, err
}

func (a *Authority) discardCheckpointLocked(ctx context.Context, checkpoint transfer.Checkpoint, match transfer.RecoveryMatch) (result transfer.CheckpointDiscard) {
	result.Checkpoint = checkpoint
	// Each lease borrows the bound root under a.mu. Reuse normal journal,
	// reservation and retirement checks without changing the caller's stage,
	// or resolving the user's path again after a directory replacement.
	lease := &Authority{
		root: a.root, bindingID: a.bindingID, diagnostics: a.diagnostics,
		now: a.now, openJournal: a.openJournal, stage: stageReady,
	}
	claimed, early, err := lease.claimByIDUnderDirLock(ctx, checkpoint.Operation)
	switch {
	case err != nil:
		result.Disposition, result.Err = transfer.CheckpointFailed, DiagnoseFailure(FailureLookup, err)
		return result
	case early.kind == LookupAlreadyRunning:
		result.Disposition = transfer.CheckpointBusy
		return result
	case early.kind != 0:
		result.Disposition = transfer.CheckpointUnverified
		return result
	}

	// Verify the locked identity before replay can repair or compact a journal.
	matches := func(header taskHeader) bool {
		return header.Intent.OperationID() == checkpoint.Operation && header.Intent.ShareInstance() == checkpoint.Instance && match(header.checkpoint())
	}
	header, err := readVerifiedJournalHeader(claimed.opDir, claimed.opID)
	if err != nil || !matches(header) || ctx.Err() != nil {
		result.Disposition = transfer.CheckpointUnverified
		result.Err = DiagnoseFailure(FailureLookup, errors.Join(err, ctx.Err(), claimed.taskLock.Close(), claimed.opDir.Close()))
		return result
	}
	lookup, err := lease.reopenClaimedLocked(ctx, claimed, matches, true)
	if err != nil {
		result.Disposition, result.Err = transfer.CheckpointFailed, err
		return result
	}
	op := lookup.Operation()
	if op == nil {
		result.Disposition = transfer.CheckpointUnverified
		return result
	}
	result.Scope = op.RecoveryScope()
	result.Err = op.Discard(ctx)
	switch op.Retirement() {
	case OperationRetired:
		result.Disposition = transfer.CheckpointRemoved
	case OperationCleanupPending:
		result.Disposition = transfer.CheckpointCleanupPending
	default:
		// Cancellation before retirement leaves the lease intact.
		result.Disposition = transfer.CheckpointFailed
		result.Err = errors.Join(result.Err, DiagnoseFailure(FailureClose, op.closeResources()))
	}
	return result
}
