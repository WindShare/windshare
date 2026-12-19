// Package output owns native resumable receive output, task locking, journal
// persistence, compatible-name mapping, and recovery inventory.
package output

import (
	"context"
	"errors"
	"fmt"

	transferfault "github.com/windshare/windshare/core/transfer/fault"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/osfs/internal/containerfs"
)

var (
	ErrOutOfRange            = errors.New("osfs: range write is out of bounds or overlaps")
	ErrPathEscape            = errors.New("osfs: path escapes output root")
	ErrBusy                  = errors.New("retained output operation is currently active")
	ErrAlreadyRunning        = errors.New("matching output operation is already running")
	ErrAmbiguous             = errors.New("matching output operation ownership is ambiguous")
	ErrOperationChanged      = errors.New("retained output operation no longer matches")
	ErrInvalidContract       = errors.New("native recovery contract is invalid")
	ErrUnsafeNamespace       = containerfs.ErrUnsafeNamespace
	ErrDestinationChanged    = containerfs.ErrDestinationChanged
	ErrNamespaceCollision    = containerfs.ErrNamespaceCollision
	ErrNameRejected          = containerfs.ErrNameRejected
	ErrNamespaceLockBusy     = containerfs.ErrNamespaceLockBusy
	ErrUnsupportedOutput     = containerfs.ErrUnsupportedOutput
	ErrNotDirectory          = containerfs.ErrNotDirectory
	errStageDisplaced        = containerfs.ErrStageDisplaced
	errStageSizeMismatch     = containerfs.ErrStageSizeMismatch
	errPublicationUnverified = containerfs.ErrPublicationUnverified
)

// AttentionError preserves the attention reason and blocking operation ID when
// CreateOperation re-checks an automatic selection and hits an existing damaged
// or cleanup-pending operation.
type AttentionError struct {
	Reason    AttentionReason
	Operation receivecontract.OperationID
}

func (err *AttentionError) Error() string {
	return "retained output needs attention: " + string(err.Reason)
}

// AlreadyRunningError preserves the blocking operation ID when CreateOperation
// re-checks an automatic selection and hits an operation locked by another run.
type AlreadyRunningError struct {
	Operation receivecontract.OperationID
}

func (err *AlreadyRunningError) Error() string {
	return ErrAlreadyRunning.Error()
}

func (err *AlreadyRunningError) Unwrap() error {
	return ErrAlreadyRunning
}

func isAdmissionOutcomeError(err error) bool {
	if errors.Is(err, ErrAlreadyRunning) || errors.Is(err, ErrAmbiguous) {
		return true
	}
	_, ok := errors.AsType[*AttentionError](err)
	return ok
}

type FailureStage uint8

const (
	FailureDestinationBinding FailureStage = iota + 1
	FailureInventory
	FailureLookup
	FailureOpen
	FailureCreate
	FailureCheckpoint
	FailureDurability
	FailureClose
)

func (stage FailureStage) Valid() bool {
	return stage >= FailureDestinationBinding && stage <= FailureClose
}

func (stage FailureStage) String() string {
	switch stage {
	case FailureDestinationBinding:
		return "destination_binding"
	case FailureInventory:
		return "inventory"
	case FailureLookup:
		return "lookup"
	case FailureOpen:
		return "open"
	case FailureCreate:
		return "create"
	case FailureCheckpoint:
		return "checkpoint"
	case FailureDurability:
		return "durability"
	case FailureClose:
		return "close"
	default:
		return ""
	}
}

type AttentionReason string

const (
	AttentionNone        AttentionReason = ""
	AttentionDestination AttentionReason = "destination-ownership-unknown"
	AttentionRegistry    AttentionReason = "registry-ownership-unknown"
	AttentionLease       AttentionReason = "lease-ownership-unknown"
	AttentionOperation   AttentionReason = "operation-ownership-unknown"
	AttentionCleanup     AttentionReason = "cleanup-uncertain"
	AttentionUnclaimed   AttentionReason = "stage-ownership-unknown"
)

func (reason AttentionReason) Valid() bool {
	switch reason {
	case AttentionDestination, AttentionRegistry, AttentionLease, AttentionOperation, AttentionCleanup, AttentionUnclaimed:
		return true
	default:
		return false
	}
}

type NativeErrorClass = containerfs.NativeErrorClass

const (
	NativeErrorAccessDenied     = containerfs.NativeErrorAccessDenied
	NativeErrorSharingViolation = containerfs.NativeErrorSharingViolation
	NativeErrorNotFound         = containerfs.NativeErrorNotFound
	NativeErrorInvalidHandle    = containerfs.NativeErrorInvalidHandle
	NativeErrorUnsupported      = containerfs.NativeErrorUnsupported
	NativeErrorIO               = containerfs.NativeErrorIO
	NativeErrorNoSpace          = containerfs.NativeErrorNoSpace
	NativeErrorUnknown          = containerfs.NativeErrorUnknown
)

// ClassifyNativeError maps an underlying OS error into a closed diagnostic class
// so higher layers can present bounded guidance without leaking host paths.
func ClassifyNativeError(err error) (NativeErrorClass, bool) {
	// Rollback errors remain inspectable, but cannot replace the original
	// storage failure in user guidance (for example disk full + access denied).
	if failed, ok := errors.AsType[*failedJournalAppend](err); ok {
		return containerfs.ClassifyNativeError(failed.cause)
	}
	return containerfs.ClassifyNativeError(err)
}

// DestinationBindingReason classifies why a destination container could not be
// prepared, bound, or materialized. When a deferred destination changes while
// waiting, deletion reports NotFound and replacement by a non-directory reports
// NotADirectory; Changed covers identity drift (such as an unmounted volume or
// recreated ancestor) and newly planted symlinks or junctions.
type DestinationBindingReason uint8

const (
	DestinationBindingAccessDenied DestinationBindingReason = iota + 1
	DestinationBindingNotFound
	DestinationBindingNotADirectory
	DestinationBindingReadOnly
	DestinationBindingUnsupportedFilesystem
	DestinationBindingNoSpace
	DestinationBindingInUse
	DestinationBindingIO
	DestinationBindingChanged
	DestinationBindingInvalidPath
)

func (reason DestinationBindingReason) Valid() bool {
	return reason >= DestinationBindingAccessDenied && reason <= DestinationBindingInvalidPath
}

func (reason DestinationBindingReason) String() string {
	switch reason {
	case DestinationBindingAccessDenied:
		return "access_denied"
	case DestinationBindingNotFound:
		return "not_found"
	case DestinationBindingNotADirectory:
		return "not_a_directory"
	case DestinationBindingReadOnly:
		return "read_only"
	case DestinationBindingUnsupportedFilesystem:
		return "unsupported_filesystem"
	case DestinationBindingNoSpace:
		return "no_space"
	case DestinationBindingInUse:
		return "in_use"
	case DestinationBindingIO:
		return "io"
	case DestinationBindingChanged:
		return "changed"
	case DestinationBindingInvalidPath:
		return "invalid_path"
	default:
		return ""
	}
}

type destinationBindingStep uint8

const (
	bindingStepNone destinationBindingStep = iota
	bindingStepOpenContainer
	bindingStepProbeDestination
	bindingStepValidateSupport
)

// Diagnostic is value-only native failure evidence extracted at adapter edges.
type Diagnostic struct {
	Stage              FailureStage
	DestinationBinding DestinationBindingReason
	NativeErrorClass   NativeErrorClass
	Fault              transferfault.Fault
}

func (diagnostic Diagnostic) Valid() bool {
	if !diagnostic.Stage.Valid() {
		return false
	}
	if diagnostic.DestinationBinding != 0 &&
		(diagnostic.Stage != FailureDestinationBinding || !diagnostic.DestinationBinding.Valid()) {
		return false
	}
	if diagnostic.NativeErrorClass != 0 && !diagnostic.NativeErrorClass.Valid() {
		return false
	}
	return diagnostic.Fault.IsZero() || diagnostic.Fault.Valid()
}

type diagnosticError struct {
	diagnostic Diagnostic
	cause      error
}

func (failure *diagnosticError) Error() string {
	if failure == nil || !failure.diagnostic.Valid() {
		return "filesystem output failed"
	}
	return fmt.Sprintf("filesystem output failed at %s", failure.diagnostic.Stage)
}

func (failure *diagnosticError) Unwrap() error {
	if failure == nil {
		return nil
	}
	return failure.cause
}

func DiagnosticFor(err error) (Diagnostic, bool) {
	failure, ok := errors.AsType[*diagnosticError](err)
	if !ok || failure == nil {
		return Diagnostic{}, false
	}
	return failure.diagnostic, failure.diagnostic.Valid()
}

const (
	maximumFailureDepth = 64
	maximumFailureNodes = 1024
)

// FailureForStage extracts causes owned by one failure stage from an error tree.
// A FailureClose boundary claims every cause inside it so release failures stay
// separate from earlier operation failures.
func FailureForStage(cause error, stage FailureStage) error {
	if cause == nil || !stage.Valid() {
		return nil
	}
	budget := maximumFailureNodes
	return failureForStage(cause, stage, 0, &budget)
}

func failureForStage(cause error, stage FailureStage, depth int, budget *int) error {
	if cause == nil || depth >= maximumFailureDepth || *budget == 0 {
		return nil
	}
	*budget--
	//nolint:errorlint
	if annotated, ok := cause.(*diagnosticError); ok && annotated != nil && annotated.diagnostic.Valid() {
		if annotated.diagnostic.Stage == stage {
			return annotated
		}
		if annotated.diagnostic.Stage == FailureClose {
			// Release boundaries own every error inside them; non-close queries must not pierce them.
			return nil
		}
	}
	//nolint:errorlint
	switch value := cause.(type) {
	case interface{ Unwrap() []error }:
		var selected []error
		for _, child := range value.Unwrap() {
			if match := failureForStage(child, stage, depth+1, budget); match != nil {
				selected = append(selected, match)
			}
		}
		return errors.Join(selected...)
	case interface{ Unwrap() error }:
		return failureForStage(value.Unwrap(), stage, depth+1, budget)
	default:
		return nil
	}
}

func DiagnoseFailure(stage FailureStage, cause error) error {
	if cause == nil {
		return nil
	}
	if stage == FailureClose {
		diagnostic := buildDiagnostic(stage, cause)
		diagnostic.Stage = stage
		return &diagnosticError{diagnostic: diagnostic, cause: cause}
	}
	if errors.Is(cause, context.Canceled) || errors.Is(cause, context.DeadlineExceeded) {
		return cause
	}
	if _, existing := DiagnosticFor(cause); existing {
		return cause
	}
	return &diagnosticError{diagnostic: buildDiagnostic(stage, cause), cause: cause}
}

// diagnoseDestinationBindingFailure records step-aware destination binding
// evidence so callers never infer container absence from probe failures inside
// an already-opened directory (for example, /proc returning ENOENT on mkdir).
func diagnoseDestinationBindingFailure(step destinationBindingStep, cause error) error {
	if cause == nil {
		return nil
	}
	if errors.Is(cause, context.Canceled) || errors.Is(cause, context.DeadlineExceeded) {
		return cause
	}
	if _, existing := DiagnosticFor(cause); existing {
		return cause
	}
	diagnostic := buildDiagnostic(FailureDestinationBinding, cause)
	diagnostic.DestinationBinding = classifyDestinationBindingReason(step, cause, diagnostic.NativeErrorClass)
	return &diagnosticError{diagnostic: diagnostic, cause: cause}
}

func classifyDestinationBindingReason(
	step destinationBindingStep,
	cause error,
	nativeClass NativeErrorClass,
) DestinationBindingReason {
	if step == bindingStepValidateSupport || errors.Is(cause, ErrUnsupportedOutput) {
		return DestinationBindingUnsupportedFilesystem
	}
	if step == bindingStepNone {
		return 0
	}
	openingContainer := step == bindingStepOpenContainer
	if openingContainer && (errors.Is(cause, ErrNotDirectory) || containerfs.IsNotDirectoryError(cause)) {
		return DestinationBindingNotADirectory
	}
	if openingContainer && errors.Is(cause, ErrDestinationChanged) {
		return DestinationBindingChanged
	}
	if openingContainer && containerfs.IsInvalidPathError(cause) {
		return DestinationBindingInvalidPath
	}
	if containerfs.IsReadOnlyFilesystemError(cause) {
		return DestinationBindingReadOnly
	}
	switch nativeClass {
	case NativeErrorAccessDenied:
		return DestinationBindingAccessDenied
	case NativeErrorNotFound:
		if openingContainer {
			return DestinationBindingNotFound
		}
		return 0
	case NativeErrorUnsupported:
		return DestinationBindingUnsupportedFilesystem
	case NativeErrorSharingViolation:
		return DestinationBindingInUse
	case NativeErrorIO:
		return DestinationBindingIO
	case NativeErrorNoSpace:
		return DestinationBindingNoSpace
	default:
		return 0
	}
}

func freezeFailure(primary, cleanup error) error {
	if cleanup == nil {
		return primary
	}
	cleanup = DiagnoseFailure(FailureClose, cleanup)
	if primary == nil {
		return cleanup
	}
	return errors.Join(primary, cleanup)
}

func buildDiagnostic(stage FailureStage, cause error) Diagnostic {
	diagnostic := Diagnostic{Stage: stage}
	if native, ok := ClassifyNativeError(cause); ok {
		diagnostic.NativeErrorClass = native
	}
	// Preserve an explicit boundary fault without synthesizing
	// SessionDependencyContract for raw OS errors from non-transfer operations.
	if transferfault.BoundaryCancellation(cause) == nil {
		if boundary, ok := errors.AsType[*transferfault.BoundaryError](cause); ok && boundary != nil && boundary.Fault().Valid() {
			diagnostic.Fault = boundary.Fault()
		}
	}
	return diagnostic
}

func wrapOutputFault(ctx context.Context, code transferfault.OutputCode, op string, cause error) error {
	if cause == nil {
		return nil
	}
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return wrapOutputFaultError(code, op, cause)
}

// wrapOutputFaultError wraps a raw output I/O error without letting caller
// cancellation obscure durability or cleanup failures during tree settlement.
// Generic codes caused by volume/quota exhaustion refine via resolveOutputFault
// to OutputNoSpace.
func wrapOutputFaultError(code transferfault.OutputCode, op string, cause error) error {
	if cause == nil {
		return nil
	}
	if errors.Is(cause, context.Canceled) || errors.Is(cause, context.DeadlineExceeded) {
		return cause
	}
	scope, code := resolveOutputFault(transferfault.ScopeOutputPause, code, cause)
	value, _ := transferfault.NewOutput(scope, code)
	return transferfault.Wrap(value, fmt.Errorf("%s: %w", op, cause))
}

// wrapRetirementFailure classifies control-directory retirement and trailing
// handle-close failures consistently across FinalizeTree(Success) and
// Operation.Discard. Sharing violations (for example Windows antivirus or
// Explorer locks on .windshare-tmp) map to OutputFileAlreadyActive so callers
// advise closing apps holding those files instead of blaming permissions.
func wrapRetirementFailure(cause error) error {
	code := transferfault.OutputStateIO
	if class, ok := ClassifyNativeError(cause); ok && class == NativeErrorSharingViolation {
		code = transferfault.OutputFileAlreadyActive
	}
	return DiagnoseFailure(
		FailureClose,
		wrapOutputFaultError(code, "retire operation control directory", cause),
	)
}

// resolveOutputFault escalates destination volume or quota exhaustion to
// ScopeOutputPause + OutputNoSpace because a full volume affects the whole
// output root rather than a single isolated file; pausing immediately avoids
// burning bandwidth failing remaining sibling files one by one.
func resolveOutputFault(
	scope transferfault.Scope,
	code transferfault.OutputCode,
	cause error,
) (transferfault.Scope, transferfault.OutputCode) {
	if errors.Is(cause, errJournalTailDirty) {
		scope = transferfault.ScopeOutputPause
	}
	switch code {
	case transferfault.OutputStateIO, transferfault.OutputOwnership, transferfault.OutputNamespaceUnsafe:
		if class, ok := ClassifyNativeError(cause); ok && class == NativeErrorNoSpace {
			return transferfault.ScopeOutputPause, transferfault.OutputNoSpace
		}
	}
	return scope, code
}

func wrapFileFault(ctx context.Context, code transferfault.OutputCode, op string, cause error) error {
	if cause == nil {
		return nil
	}
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return wrapFileFaultError(code, op, cause)
}

// wrapFileFaultError wraps a file-local I/O error without letting caller
// cancellation obscure durability or cleanup failures during transaction settlement.
// Volume-wide causes such as NativeErrorNoSpace escalate via resolveOutputFault
// to ScopeOutputPause + OutputNoSpace so multi-file transfers pause immediately.
func wrapFileFaultError(code transferfault.OutputCode, op string, cause error) error {
	if cause == nil {
		return nil
	}
	if errors.Is(cause, context.Canceled) || errors.Is(cause, context.DeadlineExceeded) {
		return cause
	}
	scope, code := resolveOutputFault(transferfault.ScopeFileLocal, code, cause)
	value, _ := transferfault.NewOutput(scope, code)
	return transferfault.Wrap(value, fmt.Errorf("%s: %w", op, cause))
}
