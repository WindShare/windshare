package output

import (
	"context"
	"errors"

	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/core/transfer/receivecontract"
)

// ReopenMatching is for terminal recovery before a remote descriptor was
// available. A missing destination or match can never grant creation rights.
func (a *Authority) ReopenMatching(ctx context.Context, selector receivecontract.OperationSelection, match transfer.RecoveryMatch) (result ActiveLookup, resultErr error) {
	defer func() {
		if resultErr != nil {
			resultErr = DiagnoseFailure(FailureLookup, resultErr)
		}
	}()
	if a == nil || ctx == nil || match == nil || !selector.Valid() || selector.Kind() == receivecontract.OperationRedownload {
		return ActiveLookup{}, transfer.ErrInvalidOutputBinding
	}
	if err := ctx.Err(); err != nil {
		return ActiveLookup{}, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	// A shape probe may observe a stop after selection already ruled out
	// a continuation. That reservation cannot authorize a second lookup.
	if !a.closed && (a.stage == stageLookupHeld || a.stage == stageStopped) {
		return ActiveLookup{authority: a, kind: LookupNotFound}, nil
	}
	if a.closed || a.stage != stageReady || !a.destinationPreparedLocked() {
		return ActiveLookup{}, transfer.ErrInvalidOutputBinding
	}
	if a.root == nil {
		a.stopDeferredBindingLocked()
		return ActiveLookup{authority: a, kind: LookupNotFound}, nil
	}
	matches := func(header taskHeader) bool {
		if selector.Kind() == receivecontract.OperationByID {
			if header.Intent.OperationID() != selector.ID() {
				return false
			}
		} else if header.Redownload {
			return false
		}
		return match(header.Intent, header.RecoveryScope)
	}
	var claimed claimedTask
	var early ActiveLookup
	var err error
	if selector.Kind() == receivecontract.OperationByID {
		claimed, early, err = a.claimByIDUnderDirLock(ctx, selector.ID())
	} else {
		claimed, early, err = a.claimAutomaticUnderDirLock(ctx, matches)
	}
	if err != nil || early.kind != 0 {
		return early, err
	}
	// Selection by ID is only a lookup shortcut. Check the locked header
	// before replay can compact or repair an unrelated task's journal.
	header, err := readVerifiedJournalHeader(claimed.opDir, claimed.opID)
	if err != nil || !matches(header) || ctx.Err() != nil {
		a.stage = stageStopped
		closeErr := errors.Join(claimed.taskLock.Close(), claimed.opDir.Close())
		return ActiveLookup{authority: a, kind: LookupNotFound}, errors.Join(err, ctx.Err(), closeErr)
	}
	return a.reopenClaimedLocked(ctx, claimed, matches, true)
}
