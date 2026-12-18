package recovery

import (
	"errors"
	"slices"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/engine/internal/task"
	"github.com/windshare/windshare/engine/output"
)

var ErrContract = errors.New("recovery authority violated its contract")

type OperationState uint8

const (
	OperationIncomplete OperationState = iota + 1
	OperationResumable
	OperationCleanupPending
	OperationNeedsAttention
)

func (state OperationState) Valid() bool {
	return state >= OperationIncomplete && state <= OperationNeedsAttention
}

func (state OperationState) String() string {
	switch state {
	case OperationIncomplete:
		return "incomplete"
	case OperationResumable:
		return "resumable"
	case OperationCleanupPending:
		return "cleanup-pending"
	case OperationNeedsAttention:
		return "operation-needs-attention"
	default:
		return ""
	}
}

type BlockedReason uint8

const (
	BlockedPublicationUnknown BlockedReason = iota + 1
	BlockedCheckpointInvalid
	BlockedOwnedObjectUnknown
	BlockedRevisionConflict
	BlockedDestinationCollision
)

// BlockedReasonFor keeps a live file settlement in the same vocabulary as
// a reopened inventory. Not every generic file block identifies a checkpoint.
func BlockedReasonFor(reason transfer.ItemBlockReason) (BlockedReason, bool) {
	switch reason {
	case transfer.ItemBlockRevisionConflict:
		return BlockedRevisionConflict, true
	case transfer.ItemBlockPublicationAmbiguous:
		return BlockedPublicationUnknown, true
	case transfer.ItemBlockOwnedObjectUnknown, transfer.ItemBlockOwnershipUnknown:
		return BlockedOwnedObjectUnknown, true
	case transfer.ItemBlockCheckpointInvalid:
		return BlockedCheckpointInvalid, true
	default:
		return 0, false
	}
}

func (reason BlockedReason) Valid() bool {
	return reason >= BlockedPublicationUnknown && reason <= BlockedDestinationCollision
}

func (reason BlockedReason) String() string {
	switch reason {
	case BlockedPublicationUnknown:
		return "publication-unknown"
	case BlockedCheckpointInvalid:
		return "checkpoint-invalid"
	case BlockedOwnedObjectUnknown:
		return "owned-object-unknown"
	case BlockedRevisionConflict:
		return "revision-conflict"
	case BlockedDestinationCollision:
		return "collision"
	default:
		return ""
	}
}

type AttentionReason = output.AttentionReason

const (
	AttentionNone        = output.AttentionNone
	AttentionDestination = output.AttentionDestination
	AttentionRegistry    = output.AttentionRegistry
	AttentionLease       = output.AttentionLease
	AttentionOperation   = output.AttentionOperation
	AttentionCleanup     = output.AttentionCleanup
	AttentionUnclaimed   = output.AttentionUnclaimed
)

// A block identifies what needs attention for one logical output. It does
// not imply that the checkpoint is unusable. A disputed private file can
// coexist with a separate collision at its public destination.
type BlockedItem struct {
	ConcurrentDestination receivecontract.ReviewTarget
	ReviewTarget          receivecontract.ReviewTarget
	RestartID             string
	ArtifactPath          string
	PathKnown             bool
	Reason                BlockedReason
}

// BlockedItems belongs to one operation. A confirmation identifies a specific
// checkpoint revision, independent of how clients order or page the inventory.
type BlockedItems []BlockedItem

func (items BlockedItems) CanRestart(id string) bool {
	if id == "" {
		return false
	}
	return slices.ContainsFunc(items, func(item BlockedItem) bool {
		return item.RestartID == id && item.Valid()
	})
}

func (item BlockedItem) Valid() bool {
	if item.Reason == BlockedDestinationCollision && !destinationReview(item.ReviewTarget) {
		return false
	}
	if item.ConcurrentDestination != (receivecontract.ReviewTarget{}) &&
		(!destinationReview(item.ConcurrentDestination) ||
			(item.ReviewTarget.Kind != receivecontract.ReviewTemporaryFile && item.ReviewTarget.Kind != receivecontract.ReviewDirectory) ||
			item.Reason == BlockedDestinationCollision || item.Reason == BlockedPublicationUnknown) {
		return false
	}
	if item.ReviewTarget != (receivecontract.ReviewTarget{}) && (!item.PathKnown || !item.ReviewTarget.Valid()) {
		return false
	}
	if item.RestartID != "" && (item.Reason != BlockedRevisionConflict || item.ReviewTarget.Kind != receivecontract.ReviewTemporaryFile) {
		return false
	}
	if !item.Reason.Valid() {
		return false
	}
	if !item.PathKnown {
		return item.ArtifactPath == "" && item.Reason == BlockedCheckpointInvalid
	}
	canonical, err := receivecontract.CanonicalResultPath(item.ArtifactPath)
	return err == nil && canonical == item.ArtifactPath && item.ArtifactPath != ""
}

func destinationReview(target receivecontract.ReviewTarget) bool {
	return target.Valid() && (target.Kind == receivecontract.ReviewDestinationFile || target.Kind == receivecontract.ReviewDirectory)
}

type OperationKind uint8

const (
	OperationKindUnknown OperationKind = iota
	OperationKindFile
	OperationKindDirectory
)

func (kind OperationKind) Valid() bool {
	return kind <= OperationKindDirectory
}

// FinalizedDelivery qualifies the published counts once the output tree
// is sealed. A sender may have omitted entries from that tree.
type FinalizedDelivery struct {
	SourceOmittedEntries uint64
	CountersExact        bool
}

// RetainedMetadata projects privacy-safe intent and progress facts already
// stored in the receiver's local journal (never read keys or share links).
type RetainedMetadata struct {
	RecoveryScope     receivecontract.RecoveryScope `json:"-"`
	ShareInstance     catalog.ShareInstance
	DestinationName   string
	PhysicalName      string
	EntryKind         OperationKind
	Selection         *transfer.SelectionRules
	Delivery          *FinalizedDelivery
	PublishedFiles    uint64
	PublishedBytes    uint64
	PartialFiles      uint64
	StagedBytes       uint64
	PartialTotalBytes uint64
	// Discard can destroy these checkpoints even though retry must verify them first.
	UnverifiedBytes uint64
}

func (m *RetainedMetadata) Clone() *RetainedMetadata {
	if m == nil {
		return nil
	}
	copied := *m
	if m.Delivery != nil {
		delivery := *m.Delivery
		copied.Delivery = &delivery
	}
	if m.Selection != nil {
		rules := *m.Selection
		copied.Selection = &rules
	}
	return &copied
}

type Operation struct {
	ID           receivecontract.OperationID
	State        OperationState
	Attention    AttentionReason
	Running      bool
	BlockedItems BlockedItems
	Retained     *RetainedMetadata
}

func (operation Operation) Valid() bool {
	if operation.ID.IsZero() || !operation.State.Valid() ||
		!validAttention(operation.State, operation.Attention) {
		return false
	}
	if operation.Running && len(operation.BlockedItems) != 0 {
		return false
	}
	if m := operation.Retained; m != nil {
		if !m.EntryKind.Valid() {
			return false
		}
		if m.Delivery != nil && (operation.State != OperationCleanupPending || operation.Running ||
			m.Selection != nil || m.PartialFiles != 0 || m.StagedBytes != 0 || m.UnverifiedBytes != 0 ||
			m.PartialTotalBytes != 0 || len(operation.BlockedItems) != 0) {
			return false
		}
	}
	for _, item := range operation.BlockedItems {
		if !item.Valid() {
			return false
		}
	}
	return true
}

func validAttention(state OperationState, reason AttentionReason) bool {
	switch state {
	case OperationNeedsAttention:
		return reason.Valid() && !reason.IsCleanup()
	case OperationCleanupPending:
		return reason == AttentionNone || reason.IsCleanup()
	default:
		return reason == AttentionNone
	}
}

type Snapshot struct {
	Operations      []Operation
	RegistryUnknown bool
}

func NewSnapshot(operations []Operation, registryUnknown bool) (Snapshot, error) {
	snapshot := Snapshot{Operations: operations, RegistryUnknown: registryUnknown}.Clone()
	slices.SortFunc(snapshot.Operations, func(left, right Operation) int {
		return slices.Compare(left.ID.Bytes(), right.ID.Bytes())
	})
	if !snapshot.Valid() {
		return Snapshot{}, ErrContract
	}
	return snapshot, nil
}

func (snapshot Snapshot) Clone() Snapshot {
	cloned := Snapshot{
		Operations: slices.Clone(snapshot.Operations), RegistryUnknown: snapshot.RegistryUnknown,
	}
	for index := range cloned.Operations {
		cloned.Operations[index].BlockedItems = slices.Clone(cloned.Operations[index].BlockedItems)
		cloned.Operations[index].Retained = cloned.Operations[index].Retained.Clone()
	}
	return cloned
}

func (snapshot Snapshot) Valid() bool {
	for index, operation := range snapshot.Operations {
		if !operation.Valid() || index > 0 &&
			slices.Compare(snapshot.Operations[index-1].ID.Bytes(), operation.ID.Bytes()) >= 0 {
			return false
		}
	}
	return true
}

func (snapshot Snapshot) NeedsAttention() bool {
	if snapshot.RegistryUnknown {
		return true
	}
	for _, operation := range snapshot.Operations {
		if operation.State == OperationNeedsAttention {
			return true
		}
	}
	return false
}

type DiscardStatus string

const (
	Discarded             DiscardStatus = "discarded"
	DiscardAlreadyAbsent  DiscardStatus = "already-absent"
	DiscardProgressAtRisk DiscardStatus = "progress-at-risk"
	DiscardCleanupPending DiscardStatus = "cleanup-pending"
	DiscardNeedsAttention DiscardStatus = "operation-needs-attention"
)

type DiscardReport struct {
	Status       DiscardStatus
	ID           receivecontract.OperationID
	Attention    AttentionReason
	BlockedItems BlockedItems
}

func (report DiscardReport) Valid() bool {
	if report.ID.IsZero() {
		return false
	}
	for _, item := range report.BlockedItems {
		if !item.Valid() {
			return false
		}
	}
	switch report.Status {
	case Discarded, DiscardAlreadyAbsent, DiscardProgressAtRisk:
		return report.Attention == AttentionNone && len(report.BlockedItems) == 0
	case DiscardCleanupPending:
		return report.Attention == AttentionNone || report.Attention.IsCleanup()
	case DiscardNeedsAttention:
		return report.Attention.Valid() && !report.Attention.IsCleanup()
	default:
		return false
	}
}

type DiscardResult struct {
	Report       DiscardReport
	Failure      *Failure
	Err          error
	CleanupError error
	// The facade supplies a completed, bounded stream after native leases join.
	Observations <-chan task.Observation
}

func (result DiscardResult) Successful() bool {
	return result.Report.Valid() && result.Report.Status == Discarded && result.Err == nil &&
		result.CleanupError == nil && result.Failure == nil
}
