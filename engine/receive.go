package engine

import (
	"context"
	"slices"
	"time"

	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/link"
	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/engine/internal/receive"
	"github.com/windshare/windshare/engine/internal/task"
)

type ReceiveRecoveryAction = receive.RecoveryAction
type ReceiveRecoveryReason = receive.RecoveryReason
type ReceiveShareStopSource = receive.ShareStopSource
type ReceiveStopEvidence = receive.StopEvidence
type ReceiveStopAssessment = receive.StopAssessment
type ReceiveSourceDriftState = receive.SourceDriftState
type ReceiveRecoveryOutcome = receive.RecoveryOutcome
type ReceiveProgressRetention = receive.ProgressRetention
type ReceiveCleanupScope = receive.CleanupScope
type ReceiveFileFailureKind = receive.FileFailureKind
type ReceiveFileFailure = receive.FileFailure
type ReceiveDirectoryFailureKind = receive.DirectoryFailureKind
type ReceiveDirectoryFailure = receive.DirectoryFailure
type ReceiveItemFailures = receive.ItemFailures

// ReceivePause describes a settled receive attempt while the operation still
// owns its retained output and awaits a recovery decision. Both Failure and
// ItemFailures are closed, privacy-safe domain projections computed by Engine.
type ReceivePause struct {
	// RelayRetryAfter is the remaining wait at pause time when every relay is cooling down.
	RelayRetryAfter time.Duration
	Operation       receivecontract.OperationID
	Recovery        ReceiveRecoveryOutcome
	Failure         Failure
	Actions         []ReceiveRecoveryAction
	ItemFailures    ReceiveItemFailures
	Transfer        transfer.JobResult
}

func (pause ReceivePause) Allows(action ReceiveRecoveryAction) bool {
	return slices.Contains(pause.Actions, action)
}

const (
	ReceiveRecoveryExit                       = receive.RecoveryExit
	ReceiveRecoveryRetry                      = receive.RecoveryRetry
	ReceiveRecoveryDiscard                    = receive.RecoveryDiscard
	ReceiveRecoveryTransferCompleted          = receive.RecoveryTransferCompleted
	ReceiveRecoveryTransferFailure            = receive.RecoveryTransferFailure
	ReceiveRecoveryCollision                  = receive.RecoveryCollision
	ReceiveRecoveryOwnershipUnknown           = receive.RecoveryOwnershipUnknown
	ReceiveRecoveryCheckpointRevisionConflict = receive.RecoveryCheckpointRevisionConflict
	ReceiveRecoverySelectionMissing           = receive.RecoverySelectionMissing
	ReceiveRecoverySourceOmitted              = receive.RecoverySourceOmitted
	ReceiveRecoveryInvalidRequest             = receive.RecoveryInvalidRequest
	ReceiveRecoveryOutputAttention            = receive.RecoveryOutputAttention
	ReceiveRecoveryContractFailure            = receive.RecoveryContractFailure
	ReceiveShareStopUnconfirmed               = receive.ShareStopUnconfirmed
	ReceiveShareStopSender                    = receive.ShareStopSender
	ReceiveShareStopRelays                    = receive.ShareStopRelays
	ReceiveSourceDriftNone                    = receive.SourceDriftNone
	ReceiveSourceDriftPartial                 = receive.SourceDriftPartial
	ReceiveSourceDriftExhausted               = receive.SourceDriftExhausted
	ReceiveRetentionNone                      = receive.RetentionNone
	ReceiveRetentionCheckpoints               = receive.RetentionCheckpoints
	ReceiveRetentionCleanupPending            = receive.RetentionCleanupPending
	ReceiveRetentionCleanupReview             = receive.RetentionCleanupReview
	ReceiveRetentionDiscarded                 = receive.RetentionDiscarded
	ReceiveCleanupNone                        = receive.CleanupScopeNone
	ReceiveCleanupOutput                      = receive.CleanupScopeOutput
	ReceiveCleanupRuntime                     = receive.CleanupScopeRuntime

	ReceiveFileFailureUnknown           = receive.FileFailureUnknown
	ReceiveFileFailureItemBlocked       = receive.FileFailureItemBlocked
	ReceiveFileFailureCollision         = receive.FileFailureCollision
	ReceiveFileFailureOutput            = receive.FileFailureOutput
	ReceiveFileFailureSourceChanged     = receive.FileFailureSourceChanged
	ReceiveFileFailureSourceUnavailable = receive.FileFailureSourceUnavailable
	ReceiveFileFailureShareStopped      = receive.FileFailureShareStopped
	ReceiveFileFailureTimedOut          = receive.FileFailureTimedOut
	ReceiveFileFailureInterrupted       = receive.FileFailureInterrupted
	ReceiveFileFailureTransfer          = receive.FileFailureTransfer

	ReceiveDirectoryFailureUnavailable   = receive.DirectoryFailureUnavailable
	ReceiveDirectoryFailureOutput        = receive.DirectoryFailureOutput
	ReceiveDirectoryFailureSourceChanged = receive.DirectoryFailureSourceChanged
)

type ReceiveRequest struct {
	Admission    ReceiveOutputAdmission
	OperationID  receivecontract.OperationID
	Capability   link.Link
	Session      *ReceiveSession
	Only         []string
	Selection    *transfer.SelectionRules
	Connectivity ConnectivityPolicy
	WaitTimeout  time.Duration
	Output       OutputFactory
	Destination  string
	Diagnostics  diagnostics.Sink
	OnPause      func(context.Context, ReceivePause) (ReceiveRecoveryAction, error)
}
type ReceiveOutputAdmission = receive.OutputAdmission

const (
	ReceiveCreateOrResume = receive.OutputCreateOrResume
	ReceiveResumeExisting = receive.OutputResumeExisting
	ReceiveRedownload     = receive.OutputRedownload
)

type ReceiveResult = receive.Result
type ReceiveSettlementInput = receive.SettlementInput
type ReceiveFailure = receive.Failure
type ReceiveFailureCode = receive.FailureCode
type ReceiveLocalFailure = receive.LocalFailure
type ReceiveClock = receive.Clock
type ReceiveTicker = receive.Ticker
type ReceivePeerStarter = receive.PeerStarter
type ReceivePeerAttempt = receive.PeerAttempt
type ReceivePeerOutcome = receive.PeerOutcome
type ReceivePeerDisposition = receive.PeerDisposition
type ConnectivityPolicy = receive.ConnectivityPolicy

type OutputFactory = receive.OutputFactory
type OutputFactoryFunc = receive.OutputFactoryFunc
type OutputConfig = receive.OutputConfig
type OutputAuthority = receive.OutputAuthority
type OutputLookup = receive.OutputLookup
type OutputLookupKind = receive.OutputLookupKind
type OutputReservation = receive.OutputReservation
type OutputOperation = receive.OutputOperation
type NameAdjustment = receive.NameAdjustment
type NameAdjustmentSummary = receive.NameAdjustmentSummary

const MaxNameAdjustmentSamples = receive.MaxNameAdjustmentSamples

const (
	ConnectivityAuto                 = receive.ConnectivityAuto
	ConnectivityRelayOnly            = receive.ConnectivityRelayOnly
	ConnectivityP2POnly              = receive.ConnectivityP2POnly
	ReceivePeerFallbackAllowed       = receive.PeerFallbackAllowed
	ReceivePeerSessionUnavailable    = receive.PeerSessionUnavailable
	ReceivePeerSessionUnsafe         = receive.PeerSessionUnsafe
	ReceivePeerLocalStop             = receive.PeerLocalStop
	OutputLookupCreateReady          = receive.OutputLookupCreateReady
	OutputLookupNotFound             = receive.OutputLookupNotFound
	OutputLookupReopened             = receive.OutputLookupReopened
	OutputLookupAlreadyRunning       = receive.OutputLookupAlreadyRunning
	OutputLookupNeedsAttention       = receive.OutputLookupNeedsAttention
	OutputLookupAmbiguous            = receive.OutputLookupAmbiguous
	ReceiveLocalFailureNone          = receive.LocalFailureNone
	ReceiveLocalSelectionMissing     = receive.LocalSelectionMissing
	ReceiveLocalRevisionConflict     = receive.LocalRevisionConflict
	ReceiveLocalCheckpointInvalid    = receive.LocalCheckpointInvalid
	ReceiveLocalOwnedObjectUnknown   = receive.LocalOwnedObjectUnknown
	ReceiveLocalDestinationCollision = receive.LocalDestinationCollision
	ReceiveLocalSourceOmitted        = receive.LocalSourceOmitted
)

var ErrInvalidConnectivityPolicy = receive.ErrInvalidConnectivityPolicy
var ErrInvalidReceiveResult = receive.ErrInvalidResult

type ReceiveTask struct {
	*Task[ReceiveResult]
	tracker *receive.Tracker
}

func (engine *Engine) StartReceive(ctx context.Context, request ReceiveRequest) (*ReceiveTask, error) {
	// Admission transfers value ownership before asynchronous work can outlive its caller.
	capability := cloneLink(request.Capability)
	var discovery relayset.CandidateDiscovery
	var resolvedRelays []string
	if request.Session == nil {
		known, discover, resolveErr := engine.network.Resolve(capability)
		if resolveErr != nil {
			return nil, resolveErr
		}
		resolvedRelays = known
		discovery = discover
	}
	var selection *transfer.SelectionRules
	if request.Selection != nil {
		copied := *request.Selection
		selection = &copied
	}
	var session *receive.Session
	if request.Session != nil {
		session = request.Session.internal
	}
	internalRequest := receive.Request{
		Admission:    request.Admission,
		OperationID:  request.OperationID,
		Capability:   capability,
		Session:      session,
		Only:         append([]string(nil), request.Only...),
		Selection:    selection,
		Connectivity: request.Connectivity,
		WaitTimeout:  request.WaitTimeout,
		Output:       request.Output,
		Destination:  request.Destination,
		Diagnostics:  request.Diagnostics,
	}
	if request.OnPause != nil {
		onPause := request.OnPause
		internalRequest.OnPause = func(ctx context.Context, paused receive.Pause) (receive.RecoveryAction, error) {
			return onPause(ctx, projectReceivePause(paused))
		}
	}
	tracker := receive.NewTracker(request.Destination)
	injected := engine.config.Receive
	dependencies := receive.Dependencies{
		Clock: injected.Clock, ReceiverDial: receiveDial(injected.ReceiverDial),
		Recovery: injected.Recovery.native(), PeerFactory: injected.PeerFactory,
		Connectivity:   engine.connectivity,
		Capacity:       engine.receiveCapacity,
		ResolvedRelays: resolvedRelays,
		Discovery:      discovery,
		RelayAliases:   engine.network.VerifiedAliases,
		ICEPool:        engine.network.ICEPool,
		SleepInhibitor: engine.config.SleepInhibitor,
		Tracker:        tracker,
	}
	current, err := startWorkflow(engine, ctx, "receive", internalRequest.Diagnostics, func(ctx context.Context, control task.Control) task.Completion[receive.Result] {
		dependencies.Control = control
		internalRequest.Diagnostics = control.Diagnostics
		return receive.Run(ctx, internalRequest, dependencies)
	})
	if err != nil {
		return nil, err
	}
	return &ReceiveTask{Task: current, tracker: tracker}, nil
}

func cloneLink(value link.Link) link.Link {
	value.ReadSecret = append([]byte(nil), value.ReadSecret...)
	value.PKHash = append([]byte(nil), value.PKHash...)
	value.Relays = append([]string(nil), value.Relays...)
	value.NodeAliases = append([]string(nil), value.NodeAliases...)
	return value
}

func projectReceivePause(paused receive.Pause) ReceivePause {
	failure, _ := DescribeFailure(paused.Cause)
	return ReceivePause{
		RelayRetryAfter: paused.RelayRetryAfter,
		Operation:       paused.Operation,
		Recovery:        paused.Recovery,
		Failure:         failure,
		Actions:         paused.Actions,
		ItemFailures:    paused.ItemFailures,
		Transfer:        paused.Transfer,
	}
}

func ParseConnectivityPolicy(value string) (ConnectivityPolicy, error) {
	return receive.ParseConnectivityPolicy(value)
}

func NewReceivePeerOutcome(disposition ReceivePeerDisposition, cause error) ReceivePeerOutcome {
	return receive.NewPeerOutcome(disposition, cause)
}

func SettleReceive(input ReceiveSettlementInput) (TaskCompletion[ReceiveResult], error) {
	result, err := receive.Settle(input)
	result.Settlement = result.Checked()
	return result, err
}
