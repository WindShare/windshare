package resumecommand

import (
	"context"
	"errors"

	"github.com/windshare/windshare/adapters/filesystem"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/engine/output"
	"github.com/windshare/windshare/engine/recovery"
)

const (
	resumeListStatusReady          = "ready"
	resumeListStatusNeedsAttention = "needs-attention"
	resumeBusyStatus               = "busy"
	resumeCancelledStatus          = "cancelled"

	resumeDiscardStatusDiscarded      = "discarded"
	resumeDiscardStatusCleanupPending = "cleanup-pending"
	resumeDiscardStatusNeedsAttention = "operation-needs-attention"
	resumeDiscardStatusChanged        = "operation-changed"

	resumeNotConfirmedStatus     = "not-confirmed"
	resumeConfirmationStatus     = "confirmation-required"
	resumePublishedFileTreatment = "preserved"
	resumeForeignObjectTreatment = "preserved"

	resumeRegistryUnknownReason      = "registry-ownership-unknown"
	resumeDestinationUnknownReason   = "destination-or-registry-unverified"
	resumeDestinationBindingReason   = "destination-binding-failed"
	resumeInventoryPagingReason      = "inventory-paging-failed"
	resumeActiveLookupReason         = "active-lookup-failed"
	resumeOperationAcquisitionReason = "operation-acquisition-failed"
	resumeOperationAdmissionReason   = "operation-admission-failed"
	resumeCheckpointReconcileReason  = "checkpoint-reconciliation-failed"
	resumeNativeDurabilityReason     = "output-durability-failed"
	resumeAuthorityCloseReason       = "authority-close-failed"
	resumeDestinationBusyReason      = "destination-already-in-use"
	resumeOperationRunningReason     = "operation-already-running"
	resumeOperationChangedReason     = "operation-no-longer-matches"
	resumeOperationUnknownReason     = "operation-ownership-unknown"
	resumeTerminalRequiredReason     = "interactive-terminal-required"
	resumeConfirmationMismatchReason = "confirmation-did-not-match"
	resumeCommandCancelledReason     = "command-cancelled"
)

var (
	errResumeStateContract     = recovery.ErrContract
	errResumeTerminalRequired  = errors.New("resume discard confirmation requires an interactive terminal")
	errResumeConfirmationInput = errors.New("resume discard confirmation could not be read")
	newResumeInventorySnapshot = recovery.NewSnapshot
)

// Request is a validated resume list or discard invocation ready to execute.
type Request struct {
	action     string
	rootPath   string
	itemNumber int
}

type resumeRootRequest struct {
	rootPath string
}

type resumeDiscardRequest struct {
	rootPath   string
	itemNumber int
}

type resumeFailureDetail struct {
	Stage              output.FailureStage
	DestinationBinding output.DestinationBindingReason
	NativeClass        filesystem.NativeErrorClass
}

func (detail resumeFailureDetail) Valid() bool {
	if detail.Stage == 0 {
		return detail.DestinationBinding == 0 && detail.NativeClass == 0
	}
	if !detail.Stage.Valid() {
		return false
	}
	if detail.DestinationBinding != 0 &&
		(detail.Stage != output.FailureDestinationBinding || !detail.DestinationBinding.Valid()) {
		return false
	}
	return detail.NativeClass == 0 || detail.NativeClass.Valid()
}

// Native OS error classes only refine a stage surfaced by engine/recovery;
// control and race outcomes (changed/busy/cancelled) keep Detail empty.
func presentFailureDetail(failure *recovery.Failure) resumeFailureDetail {
	if failure == nil || failure.Detail.Stage == 0 {
		return resumeFailureDetail{}
	}
	detail := resumeFailureDetail{
		Stage:              failure.Detail.Stage,
		DestinationBinding: failure.Detail.DestinationBinding,
	}
	if native, ok := filesystem.FailureDetailFor(failure.Cause); ok && native.Stage == detail.Stage {
		detail.NativeClass = native.NativeErrorClass
	}
	return detail
}

type resumeOperationState = recovery.OperationState
type resumeOperation = recovery.Operation
type resumeBlockedItem = recovery.BlockedItem
type resumeInventorySnapshot = recovery.Snapshot
type resumeDiscardReport = recovery.DiscardReport

const (
	resumeOperationIncomplete       = recovery.OperationIncomplete
	resumeOperationResumable        = recovery.OperationResumable
	resumeOperationCleanupPending   = recovery.OperationCleanupPending
	resumeOperationNeedsAttention   = recovery.OperationNeedsAttention
	resumeBlockedPublicationUnknown = recovery.BlockedPublicationUnknown
	resumeBlockedCheckpointInvalid  = recovery.BlockedCheckpointInvalid
)

type resumeStateInventory interface {
	Snapshot() (resumeInventorySnapshot, error)
	DiscardRestriction() *recovery.Failure
	CheckDiscard(receivecontract.OperationID) *recovery.Failure
	Discard(context.Context, receivecontract.OperationID) recovery.DiscardResult
}

type resumeStateInventoryOpener interface {
	OpenResumeStateInventory(context.Context, string) (resumeStateInventory, error)
}

type resumeConfirmationTerminal interface {
	Interactive() bool
	ReadLine(context.Context, string) (string, error)
}

type resumeRequestParser interface {
	ParseRoot(string, []string) (resumeRootRequest, error)
	ParseDiscard([]string) (resumeDiscardRequest, error)
}

type resumeRenderer interface {
	Usage() string
	Inventory(resumeInventorySnapshot) (string, bool, error)
	ListControlStatus(string, string, resumeFailureDetail) (string, error)
	DiscardPrompt(int, resumeOperation, string) (string, error)
	DiscardControlStatus(string, int, string, resumeFailureDetail) (string, error)
	DiscardReport(int, resumeDiscardReport) (string, error)
}

type resumeOutput interface {
	WriteResult(string) error
	WriteUsage(string)
}

type resumeLogger interface {
	Logf(string, ...any)
}

type resumeDependencies struct {
	inventories  resumeStateInventoryOpener
	confirmation resumeConfirmationTerminal
	parser       resumeRequestParser
	renderer     resumeRenderer
	output       resumeOutput
	logger       resumeLogger
}
