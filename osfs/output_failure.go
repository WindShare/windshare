package osfs

import (
	"github.com/windshare/windshare/osfs/internal/output"
	"github.com/windshare/windshare/osfs/internal/pathfailure"
)

var (
	ErrOutOfRange             = output.ErrOutOfRange
	ErrPathEscape             = output.ErrPathEscape
	ErrPathTooLong            = pathfailure.ErrTooLong
	ErrOutputBusy             = output.ErrBusy
	ErrOutputAlreadyRunning   = output.ErrAlreadyRunning
	ErrOutputAmbiguous        = output.ErrAmbiguous
	ErrOutputOperationChanged = output.ErrOperationChanged
	ErrRecoveryContract       = output.ErrInvalidContract
)

type OutputAttentionError = output.AttentionError
type OutputAlreadyRunningError = output.AlreadyRunningError

type OutputFailureStage = output.FailureStage

const (
	OutputFailureDestinationBinding = output.FailureDestinationBinding
	OutputFailureInventory          = output.FailureInventory
	OutputFailureLookup             = output.FailureLookup
	OutputFailureOpen               = output.FailureOpen
	OutputFailureCreate             = output.FailureCreate
	OutputFailureCheckpoint         = output.FailureCheckpoint
	OutputFailureDurability         = output.FailureDurability
	OutputFailureClose              = output.FailureClose
)

type OutputDestinationBindingReason = output.DestinationBindingReason

const (
	OutputDestinationBindingAccessDenied          = output.DestinationBindingAccessDenied
	OutputDestinationBindingNotFound              = output.DestinationBindingNotFound
	OutputDestinationBindingNotADirectory         = output.DestinationBindingNotADirectory
	OutputDestinationBindingReadOnly              = output.DestinationBindingReadOnly
	OutputDestinationBindingUnsupportedFilesystem = output.DestinationBindingUnsupportedFilesystem
	OutputDestinationBindingNoSpace               = output.DestinationBindingNoSpace
	OutputDestinationBindingInUse                 = output.DestinationBindingInUse
	OutputDestinationBindingIO                    = output.DestinationBindingIO
	OutputDestinationBindingChanged               = output.DestinationBindingChanged
	OutputDestinationBindingInvalidPath           = output.DestinationBindingInvalidPath
)

type OutputLookupKind = output.LookupKind

const (
	OutputLookupCreateReady    = output.LookupCreateReady
	OutputLookupNotFound       = output.LookupNotFound
	OutputLookupReopened       = output.LookupReopened
	OutputLookupAlreadyRunning = output.LookupAlreadyRunning
	OutputLookupNeedsAttention = output.LookupNeedsAttention
	OutputLookupAmbiguous      = output.LookupAmbiguous
)

type OutputOperationRetirement = output.OperationRetirement

const (
	OutputOperationRetained       = output.OperationRetained
	OutputOperationCleanupPending = output.OperationCleanupPending
	OutputOperationCleanupReview  = output.OperationCleanupReview
	OutputOperationRetired        = output.OperationRetired
)

type OutputAttentionReason = output.AttentionReason

const (
	OutputAttentionNone        = output.AttentionNone
	OutputAttentionDestination = output.AttentionDestination
	OutputAttentionRegistry    = output.AttentionRegistry
	OutputAttentionLease       = output.AttentionLease
	OutputAttentionOperation   = output.AttentionOperation
	OutputAttentionCleanup     = output.AttentionCleanup
	OutputAttentionUnclaimed   = output.AttentionUnclaimed
)

type NativeErrorClass = output.NativeErrorClass

const (
	NativeErrorAccessDenied     = output.NativeErrorAccessDenied
	NativeErrorSharingViolation = output.NativeErrorSharingViolation
	NativeErrorNotFound         = output.NativeErrorNotFound
	NativeErrorInvalidHandle    = output.NativeErrorInvalidHandle
	NativeErrorUnsupported      = output.NativeErrorUnsupported
	NativeErrorIO               = output.NativeErrorIO
	NativeErrorNoSpace          = output.NativeErrorNoSpace
	NativeErrorUnknown          = output.NativeErrorUnknown
)

type OutputDiagnostic = output.Diagnostic

// OutputDiagnosticFor returns native OS-error detail from a failure without
// exposing provider paths or handles.
func OutputDiagnosticFor(err error) (OutputDiagnostic, bool) {
	return output.DiagnosticFor(err)
}

// OutputFailureForStage extracts causes owned by one native output failure stage.
func OutputFailureForStage(err error, stage OutputFailureStage) error {
	return output.FailureForStage(err, stage)
}
