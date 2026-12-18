package osfs

import (
	"context"

	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/osfs/internal/output"
)

type (
	RecoveryInventory       = output.RecoveryInventory
	RecoverySummary         = output.RecoverySummary
	DeliverySummary         = output.DeliverySummary
	RecoveryItem            = output.RecoveryItem
	RecoveryListStatus      = output.RecoveryListStatus
	RecoveryOperationState  = output.RecoveryOperationState
	RecoveryItemState       = output.RecoveryItemState
	RecoveryItemBlockReason = output.RecoveryItemBlockReason
	RecoveryEntryKind       = output.RecoveryEntryKind
	RecoveryClosedReason    = output.AttentionReason
)

const (
	RecoveryListReady          = output.RecoveryListReady
	RecoveryListNeedsAttention = output.RecoveryListNeedsAttention

	RecoveryOperationIncomplete     = output.RecoveryOperationIncomplete
	RecoveryOperationResumable      = output.RecoveryOperationResumable
	RecoveryOperationCleanupPending = output.RecoveryOperationCleanupPending
	RecoveryOperationNeedsAttention = output.RecoveryOperationNeedsAttention
	RecoveryOperationDiscarded      = output.RecoveryOperationDiscarded
	RecoveryOperationAlreadyAbsent  = output.RecoveryOperationAlreadyAbsent
	RecoveryOperationProgressAtRisk = output.RecoveryOperationProgressAtRisk

	RecoveryItemIncomplete = output.RecoveryItemIncomplete
	RecoveryItemResumable  = output.RecoveryItemResumable
	RecoveryItemPublished  = output.RecoveryItemPublished
	RecoveryItemFailed     = output.RecoveryItemFailed
	RecoveryItemBlocked    = output.RecoveryItemBlocked

	RecoveryItemBlockNone                 = output.RecoveryItemBlockNone
	RecoveryItemBlockPublicationUnknown   = output.RecoveryItemBlockPublicationUnknown
	RecoveryItemBlockCheckpointInvalid    = output.RecoveryItemBlockCheckpointInvalid
	RecoveryItemBlockOwnedObjectUnknown   = output.RecoveryItemBlockOwnedObjectUnknown
	RecoveryItemBlockRevisionConflict     = output.RecoveryItemBlockRevisionConflict
	RecoveryItemBlockDestinationCollision = output.RecoveryItemBlockDestinationCollision

	RecoveryEntryKindUnknown    = output.RecoveryEntryKindUnknown
	RecoveryEntryKindSingleFile = output.RecoveryEntryKindSingleFile
	RecoveryEntryKindResultRoot = output.RecoveryEntryKindResultRoot

	RecoveryReasonNone                 = output.AttentionNone
	RecoveryReasonDestinationOwnership = output.AttentionDestination
	RecoveryReasonRegistryOwnership    = output.AttentionRegistry
	RecoveryReasonLeaseOwnership       = output.AttentionLease
	RecoveryReasonOperationOwnership   = output.AttentionOperation
	RecoveryReasonCleanupUncertain     = output.AttentionCleanup
	RecoveryReasonUnclaimedStage       = output.AttentionUnclaimed
)

type RecoveryConfig struct {
	RootPath    string
	Diagnostics diagnostics.Sink
}

// RecoveryAuthority inspects and discards retained native receive state.
// Each call reacquires the destination and releases its handles before returning.
type RecoveryAuthority struct {
	native output.Recovery
}

func NewRecoveryAuthority(cfg RecoveryConfig) *RecoveryAuthority {
	return &RecoveryAuthority{
		native: output.Recovery{
			RootPath:    cfg.RootPath,
			Diagnostics: cfg.Diagnostics,
		},
	}
}

func (authority *RecoveryAuthority) List(ctx context.Context) (RecoveryInventory, error) {
	if authority == nil {
		return RecoveryInventory{}, ErrRecoveryContract
	}
	return authority.native.List(ctx)
}

func (authority *RecoveryAuthority) Lookup(ctx context.Context, id receivecontract.OperationID) (RecoverySummary, error) {
	if authority == nil {
		return RecoverySummary{}, ErrRecoveryContract
	}
	return authority.native.Lookup(ctx, id)
}

func (authority *RecoveryAuthority) Discard(
	ctx context.Context,
	id receivecontract.OperationID,
	policy receivecontract.DiscardPolicy,
) (RecoverySummary, error) {
	if authority == nil {
		return RecoverySummary{}, ErrRecoveryContract
	}
	return authority.native.Discard(ctx, id, policy)
}
