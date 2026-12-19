package transfer

import (
	"context"
	"errors"
	"slices"
	"sync"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/transfer/fault"
	transferlanes "github.com/windshare/windshare/core/transfer/lanes"
)

func normalizeCatalogBoundary(ctx context.Context, err error) error {
	return fault.Normalize(ctx, err, catalogBoundaryFault).Err()
}

func normalizeSourceBoundary(ctx context.Context, err error) error {
	return fault.Normalize(ctx, err, sourceBoundaryFault).Err()
}

func normalizeOutputBoundary(ctx context.Context, err error) error {
	return fault.Normalize(ctx, err, outputBoundaryFault).Err()
}

// Untyped errors from output adapters breach the output contract rather than
// the remote session contract, so they pause output authority under DomainOutput.
func outputBoundaryFault(error) (fault.Fault, bool) {
	return mustOutputFault(fault.ScopeOutputPause, fault.OutputContract), true
}

func catalogBoundaryFault(err error) (fault.Fault, bool) {
	switch {
	case errors.Is(err, catalog.ErrDirectoryStale):
		return mustCatalogFault(fault.ScopeDirectoryLocal, fault.CatalogDirectoryStale), true
	case fault.IsSessionTerminal(err):
		return mustSessionFault(fault.ScopeSessionTerminal, fault.SessionTransport), true
	default:
		return fault.Fault{}, false
	}
}

func sourceBoundaryFault(err error) (fault.Fault, bool) {
	if errors.Is(err, ErrBlockInvalidated) {
		return mustSourceFault(fault.ScopeFileLocal, fault.SourceRevisionInvalidated), true
	}
	// Source evidence keeps its established precedence when transport cleanup
	// contributes another cause to the same immediate collaborator result.
	if value, known := fault.ClassifyContent(err); known {
		return value, true
	}
	switch {
	case errors.Is(err, ErrBlockIdentity):
		return mustSessionFault(fault.ScopeSessionTerminal, fault.SessionProtocol), true
	case errors.Is(err, ErrBrokerClosed), errors.Is(err, transferlanes.ErrClosed), fault.IsSessionTerminal(err):
		return mustSessionFault(fault.ScopeSessionTerminal, fault.SessionTransport), true
	default:
		return fault.Fault{}, false
	}
}

func resourceBudgetFailure(cause error) *fault.BoundaryError {
	return fault.New(mustSessionFault(fault.ScopeOutputPause, fault.SessionResourceBudget), cause)
}

func sessionProtocolFailure(cause error) *fault.BoundaryError {
	return fault.New(mustSessionFault(fault.ScopeSessionTerminal, fault.SessionProtocol), cause)
}

func sessionTransportFailure(cause error) *fault.BoundaryError {
	return fault.New(mustSessionFault(fault.ScopeSessionTerminal, fault.SessionTransport), cause)
}

func catalogDirectoryFailure(code fault.CatalogCode, cause error) *fault.BoundaryError {
	return fault.New(mustCatalogFault(fault.ScopeDirectoryLocal, code), cause)
}

func catalogIntegrityFailure(cause error) *fault.BoundaryError {
	return fault.New(mustCatalogFault(fault.ScopeSessionTerminal, fault.CatalogInvalidGeneration), cause)
}

func sourceUnavailableFailure(cause error) *fault.BoundaryError {
	return fault.New(mustSourceFault(fault.ScopeFileLocal, fault.SourceUnavailable), cause)
}

func sourceChangedFailure(cause error) *fault.BoundaryError {
	return fault.New(mustSourceFault(fault.ScopeFileLocal, fault.SourceRevisionChanged), cause)
}

func sourcePermanentFailure(cause error) *fault.BoundaryError {
	return fault.New(mustSourceFault(fault.ScopeFileLocal, fault.SourcePermanent), cause)
}

func sourceInvalidatedFailure(cause error) *fault.BoundaryError {
	return fault.New(mustSourceFault(fault.ScopeFileLocal, fault.SourceRevisionInvalidated), cause)
}

func outputFailure(scope fault.Scope, code fault.OutputCode, cause error) *fault.BoundaryError {
	value, err := fault.NewOutput(scope, code)
	if err != nil {
		return fault.DependencyContract(errors.Join(err, cause))
	}
	return fault.New(value, cause)
}

func outputContractFault(cause error) *fault.BoundaryError {
	if cause == nil {
		cause = ErrOutputContract
	}
	return outputFailure(fault.ScopeOutputPause, fault.OutputContract, cause)
}

func requireOutputPause(err error) *fault.BoundaryError {
	failure, ok := fault.Admit(err)
	if !ok {
		return fault.DependencyContract(err)
	}
	if failure.Canceled() || failure.Fault().Scope() >= fault.ScopeOutputPause {
		return failure
	}
	value := faultWithScope(failure.Fault(), fault.ScopeOutputPause)
	return fault.New(value, failure.Cause())
}

func faultWithScope(value fault.Fault, scope fault.Scope) fault.Fault {
	switch value.Domain() {
	case fault.DomainSource:
		if code, ok := value.SourceCode(); ok {
			return mustSourceFault(scope, code)
		}
	case fault.DomainCatalog:
		if code, ok := value.CatalogCode(); ok {
			return mustCatalogFault(scope, code)
		}
	case fault.DomainSession:
		if code, ok := value.SessionCode(); ok {
			return mustSessionFault(scope, code)
		}
	case fault.DomainOutput:
		if code, ok := value.OutputCode(); ok {
			projected, _ := fault.NewOutput(scope, code)
			return projected
		}
	case fault.DomainCheckpoint:
		if code, ok := value.CheckpointCode(); ok {
			projected, _ := fault.NewCheckpoint(scope, code)
			return projected
		}
	}
	return fault.DependencyContractFault()
}

func normalizedFault(err error) fault.Fault {
	return lifecyclePolicyFor(err).value
}

func closedLifecycleInterruption(failure *fault.BoundaryError) TransferInterruption {
	if failure == nil || !failure.Canceled() {
		return 0
	}
	switch {
	case errors.Is(failure.Cancellation(), context.Canceled):
		return TransferInterruptionCanceled
	case errors.Is(failure.Cancellation(), context.DeadlineExceeded):
		return TransferInterruptionDeadline
	default:
		return 0
	}
}

func closedInterruption(err error) TransferInterruption {
	failure, ok := fault.Admit(err)
	if !ok {
		return 0
	}
	return closedLifecycleInterruption(failure)
}

func isSessionCode(value fault.Fault, expected fault.SessionCode) bool {
	code, ok := value.SessionCode()
	return ok && code == expected
}

func isJobTerminalError(err error) bool {
	return lifecyclePolicyFor(err).jobTerminal()
}

func mustSourceFault(scope fault.Scope, code fault.SourceCode) fault.Fault {
	value, _ := fault.NewSource(scope, code)
	return value
}

func mustCatalogFault(scope fault.Scope, code fault.CatalogCode) fault.Fault {
	value, _ := fault.NewCatalog(scope, code)
	return value
}

func mustSessionFault(scope fault.Scope, code fault.SessionCode) fault.Fault {
	value, _ := fault.NewSession(scope, code)
	return value
}

func mustOutputFault(scope fault.Scope, code fault.OutputCode) fault.Fault {
	value, _ := fault.NewOutput(scope, code)
	return value
}

const (
	MaximumRetainedJobFailures      = 4_096
	MaximumRetainedFailurePathBytes = uint64(1) << 20
)

// Discovery and the file worker share one failure budget. The release worker
// reports through the file worker, keeping retention independent of RPC order.
type failureRetention struct {
	failureMu                      sync.Mutex
	directories                    []DirectoryJobFailure
	files                          []FileJobFailure
	revisionCleanupFailures        []RevisionCleanupFailure
	omittedRevisionCleanupFailures uint64
	itemFailurePathBytes           uint64
	cleanupPathBytes               uint64
	omittedDirectories             uint64
	omittedFiles                   uint64
	sourceDrift                    sourceDriftAccounting
	sourceDriftFailure             *fault.BoundaryError
	discoveryFault                 fault.Fault
}

func (r *failureRetention) recordRejectedAnchor(failure *fault.BoundaryError, isDirectory bool, suppressedFiles uint64) {
	r.failureMu.Lock()
	defer r.failureMu.Unlock()
	r.retainSourceDriftFailure(failure)
	r.discoveryFault = fault.Join(r.discoveryFault, failure.Fault())
	r.sourceDrift.recordRejectedAnchor(isDirectory, suppressedFiles)
}

func (r *failureRetention) recordDirectoryFailure(failure DirectoryJobFailure) {
	if !failure.Fault.Valid() {
		failure.Fault = fault.FaultOf(failure.Cause)
	}
	r.failureMu.Lock()
	r.retainSourceDriftFailure(failure.Cause)
	if failure.Stage == FailureDirectoryDiscovery {
		r.discoveryFault = fault.Join(r.discoveryFault, failure.Fault)
	}
	failure.Cause = fault.CauseOf(failure.Cause)
	r.sourceDrift.recordDirectoryFailure(isStaleDirectoryDiscoveryFailure(failure))
	if r.reserveItemFailure(failure.Path) {
		r.directories = append(r.directories, failure)
	} else if r.omittedDirectories != ^uint64(0) {
		r.omittedDirectories++
	}
	r.failureMu.Unlock()
}

func (r *failureRetention) discoveryFaultSnapshot() fault.Fault {
	r.failureMu.Lock()
	defer r.failureMu.Unlock()
	return r.discoveryFault
}

func (r *failureRetention) recordFileFailure(failure FileJobFailure) {
	if !failure.Fault.Valid() {
		failure.Fault = fault.FaultOf(failure.Cause)
	}
	if !failure.Interruption.Valid() {
		failure.Interruption = closedInterruption(failure.Cause)
	}
	if !failure.SettlementFault.Valid() {
		failure.SettlementFault = fault.FaultOf(failure.SettlementFailure)
	}
	r.failureMu.Lock()
	r.retainSourceDriftFailure(failure.Cause)
	failure.Cause = fault.CauseOf(failure.Cause)
	failure.SettlementFailure = fault.CauseOf(failure.SettlementFailure)
	r.sourceDrift.recordFileFailure(isPureSourceChangedFileFailure(failure))
	if r.reserveItemFailure(failure.Path) {
		r.files = append(r.files, failure)
	} else if r.omittedFiles != ^uint64(0) {
		r.omittedFiles++
	}
	r.failureMu.Unlock()
}

func (r *failureRetention) retainSourceDriftFailure(cause error) {
	failure, ok := fault.Admit(cause)
	if r.sourceDriftFailure == nil && ok && lifecyclePolicyFor(failure).sourceDrift() {
		r.sourceDriftFailure = failure
	}
}

func (r *failureRetention) failureSnapshot() (
	directories []DirectoryJobFailure,
	files []FileJobFailure,
	omittedDirectories uint64,
	omittedFiles uint64,
	sourceDrift sourceDriftAccounting,
	sourceDriftFailure *fault.BoundaryError) {
	r.failureMu.Lock()
	defer r.failureMu.Unlock()
	accounting := r.sourceDrift
	accounting.recorded = true
	return slices.Clone(r.directories), slices.Clone(r.files), r.omittedDirectories, r.omittedFiles,
		accounting, r.sourceDriftFailure
}

// The shared retention limits protect the job even when every release fails.
// Only item failures describe unfinished output. A later item can displace
// cleanup diagnostics from the tail, preserving the earliest retained releases.
// The caller holds failureMu.
func (r *failureRetention) reserveItemFailure(path string) bool {
	items := len(r.files) + len(r.directories)
	size := uint64(len(path))
	if items >= MaximumRetainedJobFailures || size > MaximumRetainedFailurePathBytes-r.itemFailurePathBytes {
		return false
	}
	r.itemFailurePathBytes += size
	for items+len(r.revisionCleanupFailures) >= MaximumRetainedJobFailures ||
		r.cleanupPathBytes > MaximumRetainedFailurePathBytes-r.itemFailurePathBytes {
		last := len(r.revisionCleanupFailures) - 1
		r.cleanupPathBytes -= uint64(len(r.revisionCleanupFailures[last].Path))
		r.revisionCleanupFailures[last] = RevisionCleanupFailure{}
		r.revisionCleanupFailures = r.revisionCleanupFailures[:last]
		r.omitRevisionCleanupFailure()
	}
	return true
}

func (r *failureRetention) recordRevisionCleanupFailure(failure RevisionCleanupFailure) {
	r.failureMu.Lock()
	defer r.failureMu.Unlock()
	size := uint64(len(failure.Path))
	if len(r.directories)+len(r.files)+len(r.revisionCleanupFailures) >= MaximumRetainedJobFailures ||
		size > MaximumRetainedFailurePathBytes-r.itemFailurePathBytes-r.cleanupPathBytes {
		r.omitRevisionCleanupFailure()
		return
	}
	r.revisionCleanupFailures = append(r.revisionCleanupFailures, failure)
	r.cleanupPathBytes += size
}

func (r *failureRetention) omitRevisionCleanupFailure() {
	if r.omittedRevisionCleanupFailures != ^uint64(0) {
		r.omittedRevisionCleanupFailures++
	}
}
