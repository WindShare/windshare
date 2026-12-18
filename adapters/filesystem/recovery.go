package filesystem

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"

	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/engine/recovery"
	"github.com/windshare/windshare/osfs"
)

func ValidRestartID(id string) bool {
	if len(id) != sha256.Size*2 {
		return false
	}
	raw, err := hex.DecodeString(id)
	return err == nil && hex.EncodeToString(raw) == id
}

type RecoveryConfig struct {
	RootPath    string
	Diagnostics diagnostics.Sink
}

// Recovery binds no handles until an operation is invoked.
func Recovery(cfg RecoveryConfig) *RecoveryAuthority {
	return &RecoveryAuthority{
		native: osfs.NewRecoveryAuthority(osfs.RecoveryConfig{
			RootPath:    cfg.RootPath,
			Diagnostics: cfg.Diagnostics,
		}),
	}
}

// RecoveryAuthority projects native recovery evidence for one destination.
type RecoveryAuthority struct {
	native *osfs.RecoveryAuthority
}

var _ recovery.Authority = (*RecoveryAuthority)(nil)

func (authority *RecoveryAuthority) List(ctx context.Context) (recovery.Snapshot, error) {
	inventory, err := authority.native.List(ctx)
	if err != nil {
		return recovery.Snapshot{}, sealRecoveryError(err)
	}
	return projectRecoveryInventory(inventory)
}

// Lookup returns nil only for a missing or retired operation. Unreadable
// evidence must never certify an empty checkpoint.
func (authority *RecoveryAuthority) Lookup(ctx context.Context, id receivecontract.OperationID) (*recovery.Operation, error) {
	summary, err := authority.native.Lookup(ctx, id)
	if err != nil {
		return nil, sealRecoveryError(err)
	}
	if !summary.Valid() || summary.OperationID() != id {
		return nil, recovery.ErrContract
	}
	if summary.State() == osfs.RecoveryOperationAlreadyAbsent {
		return nil, nil
	}
	op, err := projectRecoverySummary(summary)
	if err != nil {
		return nil, err
	}
	return &op, nil
}

func (authority *RecoveryAuthority) Discard(
	ctx context.Context,
	id receivecontract.OperationID,
	policy receivecontract.DiscardPolicy,
) (recovery.DiscardReport, error) {
	summary, discardErr := authority.native.Discard(ctx, id, policy)
	discardErr = sealRecoveryError(discardErr)
	if !summary.Valid() {
		return recovery.DiscardReport{}, discardErr
	}
	report, projectionErr := projectDiscardSummary(summary)
	return report, errors.Join(projectionErr, discardErr)
}

func sealRecoveryError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, osfs.ErrRecoveryContract) && !errors.Is(err, recovery.ErrContract) {
		err = errors.Join(recovery.ErrContract, err)
	}
	return sealOutputError(err)
}

func projectRecoveryInventory(inventory osfs.RecoveryInventory) (recovery.Snapshot, error) {
	switch inventory.Status() {
	case osfs.RecoveryListReady, osfs.RecoveryListNeedsAttention:
	default:
		return recovery.Snapshot{}, recovery.ErrContract
	}
	summaries := inventory.Summaries()
	operations := make([]recovery.Operation, 0, len(summaries))
	for _, summary := range summaries {
		operation, err := projectRecoverySummary(summary)
		if err != nil {
			return recovery.Snapshot{}, err
		}
		operations = append(operations, operation)
	}
	snapshot, err := recovery.NewSnapshot(operations, inventory.UnknownEntries())
	if err != nil {
		return recovery.Snapshot{}, err
	}
	needsAttention := snapshot.NeedsAttention()
	if (inventory.Status() == osfs.RecoveryListReady && needsAttention) ||
		(inventory.Status() == osfs.RecoveryListNeedsAttention && !needsAttention) {
		return recovery.Snapshot{}, recovery.ErrContract
	}
	return snapshot, nil
}

func projectRecoverySummary(summary osfs.RecoverySummary) (recovery.Operation, error) {
	// An empty operation directory whose final rmdir failed after state.log was
	// unlinked has no journal left to derive an intent digest from, matching
	// projectDiscardSummary's contract for journal-less cleanup states.
	if !summary.Valid() || summary.OperationID().IsZero() || summary.StateGeneration() == 0 ||
		(summary.State() != osfs.RecoveryOperationCleanupPending && summary.ReceiveIntentDigest().IsZero()) {
		return recovery.Operation{}, recovery.ErrContract
	}
	state, err := projectOperationState(summary.State())
	if err != nil {
		return recovery.Operation{}, err
	}
	attention, err := projectAttentionReason(summary.NeedsAttentionReason())
	if err != nil {
		return recovery.Operation{}, err
	}
	operation := recovery.Operation{
		ID:        summary.OperationID(),
		State:     state,
		Attention: attention,
		Running:   summary.Busy(),
		Retained:  projectRetainedMetadata(summary),
	}
	operation.BlockedItems, err = projectBlockedItems(summary.Items())
	if err != nil {
		return recovery.Operation{}, err
	}
	if !operation.Valid() {
		return recovery.Operation{}, recovery.ErrContract
	}
	return operation, nil
}

func projectDiscardSummary(summary osfs.RecoverySummary) (recovery.DiscardReport, error) {
	if !summary.Valid() || summary.OperationID().IsZero() {
		return recovery.DiscardReport{}, recovery.ErrContract
	}
	attention, err := projectAttentionReason(summary.NeedsAttentionReason())
	if err != nil {
		return recovery.DiscardReport{}, err
	}
	report := recovery.DiscardReport{
		ID:        summary.OperationID(),
		Attention: attention,
	}
	switch summary.State() {
	case osfs.RecoveryOperationProgressAtRisk:
		report.Status = recovery.DiscardProgressAtRisk
	case osfs.RecoveryOperationDiscarded:
		report.Status = recovery.Discarded
	case osfs.RecoveryOperationAlreadyAbsent:
		report.Status = recovery.DiscardAlreadyAbsent
	case osfs.RecoveryOperationCleanupPending:
		report.Status = recovery.DiscardCleanupPending
	case osfs.RecoveryOperationNeedsAttention:
		report.Status = recovery.DiscardNeedsAttention
	default:
		return recovery.DiscardReport{}, recovery.ErrContract
	}
	report.BlockedItems, err = projectBlockedItems(summary.Items())
	if err != nil {
		return recovery.DiscardReport{}, err
	}
	if !report.Valid() {
		return recovery.DiscardReport{}, recovery.ErrContract
	}
	return report, nil
}

func projectOperationState(state osfs.RecoveryOperationState) (recovery.OperationState, error) {
	switch state {
	case osfs.RecoveryOperationIncomplete:
		return recovery.OperationIncomplete, nil
	case osfs.RecoveryOperationResumable:
		return recovery.OperationResumable, nil
	case osfs.RecoveryOperationCleanupPending:
		return recovery.OperationCleanupPending, nil
	case osfs.RecoveryOperationNeedsAttention:
		return recovery.OperationNeedsAttention, nil
	default:
		// Terminal cleanup leaves no resumable operation to list.
		return 0, recovery.ErrContract
	}
}

func projectAttentionReason(reason osfs.RecoveryClosedReason) (recovery.AttentionReason, error) {
	switch reason {
	case osfs.RecoveryReasonNone:
		return recovery.AttentionNone, nil
	case osfs.RecoveryReasonDestinationOwnership:
		return recovery.AttentionDestination, nil
	case osfs.RecoveryReasonRegistryOwnership:
		return recovery.AttentionRegistry, nil
	case osfs.RecoveryReasonLeaseOwnership:
		return recovery.AttentionLease, nil
	case osfs.RecoveryReasonOperationOwnership:
		return recovery.AttentionOperation, nil
	case osfs.RecoveryReasonUnclaimedStage:
		return recovery.AttentionUnclaimed, nil
	case osfs.RecoveryReasonCleanupUncertain:
		return recovery.AttentionCleanup, nil
	default:
		return "", recovery.ErrContract
	}
}

func projectBlockedItems(items []osfs.RecoveryItem) ([]recovery.BlockedItem, error) {
	var blocked []recovery.BlockedItem
	for _, item := range items {
		// Even a fully reusable stage can have a contested destination.
		if item.BlockReason() == osfs.RecoveryItemBlockNone {
			continue
		}
		review, err := projectBlockedItem(item)
		if err != nil {
			return nil, err
		}
		blocked = append(blocked, review)
	}
	return blocked, nil
}

func projectBlockedItem(item osfs.RecoveryItem) (recovery.BlockedItem, error) {
	reason, err := projectBlockedReason(item.BlockReason())
	if err != nil {
		return recovery.BlockedItem{}, err
	}
	projected := recovery.BlockedItem{
		ArtifactPath:          item.CanonicalPath(),
		ReviewTarget:          item.ReviewTarget(),
		ConcurrentDestination: item.ConcurrentDestination(),
		RestartID:             item.RestartID(),
		PathKnown:             item.CanonicalPath() != "",
		Reason:                reason,
	}
	// A diagnostic reference identifies a corrupt control record. It is authority
	// evidence, not a user artifact path, so it is intentionally never projected.
	if !projected.PathKnown && item.Reference() == "" {
		return recovery.BlockedItem{}, recovery.ErrContract
	}
	if !projected.Valid() {
		return recovery.BlockedItem{}, recovery.ErrContract
	}
	return projected, nil
}

func projectBlockedReason(reason osfs.RecoveryItemBlockReason) (recovery.BlockedReason, error) {
	switch reason {
	case osfs.RecoveryItemBlockDestinationCollision:
		return recovery.BlockedDestinationCollision, nil
	case osfs.RecoveryItemBlockPublicationUnknown:
		return recovery.BlockedPublicationUnknown, nil
	case osfs.RecoveryItemBlockCheckpointInvalid:
		return recovery.BlockedCheckpointInvalid, nil
	case osfs.RecoveryItemBlockOwnedObjectUnknown:
		return recovery.BlockedOwnedObjectUnknown, nil
	case osfs.RecoveryItemBlockRevisionConflict:
		return recovery.BlockedRevisionConflict, nil
	default:
		return 0, recovery.ErrContract
	}
}

func projectRetainedMetadata(summary osfs.RecoverySummary) *recovery.RetainedMetadata {
	rules, hasSelection := summary.SelectionRules()
	delivery, finalized := summary.FinalizedDelivery()
	hasMetadata := finalized || !summary.ShareInstance().IsZero() ||
		summary.DestinationName() != "" ||
		summary.PhysicalName() != "" ||
		hasSelection ||
		summary.PublishedFiles() > 0 ||
		summary.PartialFiles() > 0 ||
		summary.StagedBytes() > 0 ||
		summary.UnverifiedBytes() > 0
	if !hasMetadata {
		return nil
	}
	meta := &recovery.RetainedMetadata{
		ShareInstance:     summary.ShareInstance(),
		RecoveryScope:     summary.RecoveryScope(),
		DestinationName:   summary.DestinationName(),
		PhysicalName:      summary.PhysicalName(),
		PublishedFiles:    summary.PublishedFiles(),
		PublishedBytes:    summary.PublishedBytes(),
		PartialFiles:      summary.PartialFiles(),
		StagedBytes:       summary.StagedBytes(),
		UnverifiedBytes:   summary.UnverifiedBytes(),
		PartialTotalBytes: summary.PartialTotalBytes(),
	}
	if finalized {
		meta.Delivery = &recovery.FinalizedDelivery{
			SourceOmittedEntries: delivery.SourceOmittedEntries,
			CountersExact:        delivery.CountersExact,
		}
	}
	switch summary.EntryKind() {
	case osfs.RecoveryEntryKindSingleFile:
		meta.EntryKind = recovery.OperationKindFile
	case osfs.RecoveryEntryKindResultRoot:
		meta.EntryKind = recovery.OperationKindDirectory
	}
	if hasSelection {
		meta.Selection = &rules
	}
	return meta
}
