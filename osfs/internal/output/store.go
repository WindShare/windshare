package output

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"sync"
	"time"

	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/transfer"
	transferfault "github.com/windshare/windshare/core/transfer/fault"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/osfs/internal/containerfs"
)

const (
	maxIdentityAttempts  = 8
	maxReservationProbes = 1024
)

type LookupKind uint8

const (
	LookupCreateReady LookupKind = iota + 1
	LookupNotFound
	LookupReopened
	LookupAlreadyRunning
	LookupNeedsAttention
	LookupAmbiguous
)

type Config struct {
	RecoveryScope     receivecontract.RecoveryScope
	RootPath          string
	CreateRoot        bool
	RestartCheckpoint string
	Diagnostics       diagnostics.Sink
}

type authorityStage uint8

const (
	stageConstructed authorityStage = iota + 1
	// stageReady means PrepareDestination succeeded: either root is open, pinned,
	// and capability-certified (root != nil, pending == nil), or a missing
	// creatable destination was preflighted read-only (root == nil, pending != nil).
	stageReady
	stageLookupHeld
	stageOperationReady
	stageStopped
)

// Authority owns one caller-selected destination container across destination
// binding, operation lookup/creation, and active receive session lifecycle.
type Authority struct {
	recoveryScope     receivecontract.RecoveryScope
	rootPath          string
	createRoot        bool
	restartCheckpoint string
	diagnostics       diagnostics.Sink
	random            io.Reader
	now               func() time.Time
	openJournal       func(*containerfs.Dir, receivecontract.OperationID, func() time.Time) (*taskJournal, error)
	openReadOnly      func(*containerfs.Dir, string) (*os.File, error)
	identifyFile      func(*os.File) (nativeObjectID, error)
	probeDest         func(*containerfs.Dir) (containerfs.Capabilities, error)

	mu     sync.Mutex
	stage  authorityStage
	closed bool
	// Container binding state is orthogonal to operation stage: while stage is
	// stageReady or stageLookupHeld, exactly one of root (bound and certified)
	// or pending (read-only preflighted target awaiting materialization) is set.
	pending   *containerfs.DeferredTarget
	root      *containerfs.Dir
	caps      containerfs.Capabilities
	bindingID [32]byte
	admission *pendingAdmission
	operation *Operation
}

// claimedTask holds an opened operation directory and its exclusive
// non-blocking task.lock acquired under dirLock so full journal replay can
// proceed under task.lock after dirLock is released.
type claimedTask struct {
	opID      receivecontract.OperationID
	opDirName string
	opDir     *containerfs.Dir
	taskLock  *containerfs.FileLock
}

type pendingAdmission struct {
	selection  transfer.SelectionSpec
	redownload bool
}

type ActiveLookup struct {
	authority   *Authority
	kind        LookupKind
	admission   *pendingAdmission
	operation   *Operation
	operationID receivecontract.OperationID
	attention   AttentionReason
}

func (l ActiveLookup) Kind() LookupKind { return l.kind }
func (l ActiveLookup) Attention() AttentionReason {
	if l.kind != LookupNeedsAttention {
		return AttentionNone
	}
	return l.attention
}
func (l ActiveLookup) Operation() *Operation {
	if l.kind != LookupReopened {
		return nil
	}
	return l.operation
}

// BlockingOperation returns the existing persisted operation ID that rejected
// a single-match lookup (LookupAlreadyRunning or LookupNeedsAttention). It is
// always zero for Reopened (whose claimed Operation owns its intent directly),
// CreateReady, NotFound, and Ambiguous.
func (l ActiveLookup) BlockingOperation() receivecontract.OperationID {
	switch l.kind {
	case LookupAlreadyRunning, LookupNeedsAttention:
		return l.operationID
	default:
		return receivecontract.OperationID{}
	}
}

func New(cfg Config) (*Authority, error) {
	return &Authority{
		recoveryScope:     cfg.RecoveryScope,
		rootPath:          cfg.RootPath,
		createRoot:        cfg.CreateRoot,
		diagnostics:       cfg.Diagnostics,
		restartCheckpoint: cfg.RestartCheckpoint,
		random:            rand.Reader,
		now:               time.Now,
		openJournal:       openTaskJournal,
		openReadOnly:      openReadOnlyChild,
		identifyFile:      containerfs.NativePublicationIdentity,
		probeDest:         containerfs.ProbeDestination,
		stage:             stageConstructed,
	}, nil
}

func (a *Authority) destinationPreparedLocked() bool {
	return (a.root != nil && a.pending == nil) || (a.root == nil && a.pending != nil)
}

func (a *Authority) stopDeferredBindingLocked() {
	a.pending = nil
	a.admission = nil
	a.stage = stageStopped
}

func (a *Authority) PrepareDestination(ctx context.Context) error {
	if a == nil || ctx == nil {
		return a.failDestinationBinding(bindingStepNone, transfer.ErrInvalidOutputBinding, nil, [32]byte{})
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed || a.stage != stageConstructed {
		return a.failDestinationBindingLocked(bindingStepNone, transfer.ErrInvalidOutputBinding, nil)
	}
	root, pending, err := containerfs.PrepareContainer(a.rootPath, a.createRoot)
	if err != nil {
		a.stage = stageStopped
		return a.failOpenContainerLocked(ctx, err)
	}
	if root != nil {
		if err := a.bindOpenedRootLocked(ctx, root, "admitted", nil); err != nil {
			a.stage = stageStopped
			return err
		}
		a.stage = stageReady
		return nil
	}
	bindingID := destinationBindingID(pending.TargetPath())
	a.pending = pending
	a.bindingID = bindingID
	a.stage = stageReady
	emitTrace(a.diagnostics, traceEvent{
		component: "session",
		operation: "preflight_destination",
		decision:  "deferred",
		bindingID: bindingID,
	})
	return nil
}

func (a *Authority) SelectOperation(
	ctx context.Context,
	selection transfer.SelectionSpec,
	selector receivecontract.OperationSelection,
) (result ActiveLookup, resultErr error) {
	defer func() {
		if resultErr != nil {
			resultErr = DiagnoseFailure(FailureLookup, resultErr)
		}
	}()
	if a == nil || ctx == nil || selection.IsZero() || !selector.Valid() {
		return ActiveLookup{}, transfer.ErrInvalidOutputBinding
	}
	if err := ctx.Err(); err != nil {
		return ActiveLookup{}, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed || a.stage != stageReady || !a.destinationPreparedLocked() {
		return ActiveLookup{}, transfer.ErrInvalidOutputBinding
	}

	if a.root == nil {
		if _, err := a.tryBindExistingRootLocked(ctx); err != nil {
			a.stopDeferredBindingLocked()
			return ActiveLookup{}, err
		}
	}

	switch selector.Kind() {
	case receivecontract.OperationRedownload:
		adm := &pendingAdmission{selection: selection, redownload: true}
		a.admission = adm
		a.stage = stageLookupHeld
		return ActiveLookup{authority: a, kind: LookupCreateReady, admission: adm}, nil

	case receivecontract.OperationByID:
		if a.root == nil {
			a.stopDeferredBindingLocked()
			return ActiveLookup{authority: a, kind: LookupNotFound}, nil
		}
		return a.selectByIDLocked(ctx, selection, selector.ID())

	case receivecontract.OperationAutomatic:
		if a.root == nil {
			adm := &pendingAdmission{selection: selection}
			a.admission = adm
			a.stage = stageLookupHeld
			return ActiveLookup{authority: a, kind: LookupCreateReady, admission: adm}, nil
		}
		return a.selectAutomaticLocked(ctx, selection)

	default:
		return ActiveLookup{}, transfer.ErrInvalidOutputBinding
	}
}

func (a *Authority) selectByIDLocked(
	ctx context.Context,
	selection transfer.SelectionSpec,
	opID receivecontract.OperationID,
) (ActiveLookup, error) {
	claimed, early, err := a.claimByIDUnderDirLock(ctx, opID)
	if err != nil || early.kind != 0 {
		return early, err
	}
	return a.reopenClaimedLocked(ctx, claimed, selectionMatch(selection), true)
}

func (a *Authority) claimByIDUnderDirLock(
	ctx context.Context,
	opID receivecontract.OperationID,
) (claimedTask, ActiveLookup, error) {
	dirLock, err := containerfs.AcquireDirLock(a.root)
	if err != nil {
		return claimedTask{}, ActiveLookup{}, wrapOutputFault(ctx, transferfault.OutputOwnership, "lock destination directory", err)
	}
	defer dirLock.Close()

	ctrlDir, err := containerfs.OpenChildDir(a.root, ControlDirName)
	if errors.Is(err, fs.ErrNotExist) {
		a.stage = stageStopped
		return claimedTask{}, ActiveLookup{authority: a, kind: LookupNotFound}, nil
	}
	if err != nil {
		return claimedTask{}, ActiveLookup{}, wrapOutputFault(ctx, transferfault.OutputOwnership, "open control directory", err)
	}
	defer ctrlDir.Close()

	return a.claimOpUnderDirLock(ctx, ctrlDir, opID, true)
}

func (a *Authority) selectAutomaticLocked(
	ctx context.Context,
	selection transfer.SelectionSpec,
) (ActiveLookup, error) {
	claimed, early, err := a.claimAutomaticUnderDirLock(ctx, selectionMatch(selection))
	if err == nil && early.kind == LookupNotFound {
		adm := &pendingAdmission{selection: selection}
		a.admission = adm
		a.stage = stageLookupHeld
		return ActiveLookup{authority: a, kind: LookupCreateReady, admission: adm}, nil
	}
	if err != nil || early.kind != 0 {
		return early, err
	}
	return a.reopenClaimedLocked(ctx, claimed, selectionMatch(selection), false)
}

func (a *Authority) claimAutomaticUnderDirLock(
	ctx context.Context,
	match func(taskHeader) bool,
) (claimedTask, ActiveLookup, error) {
	dirLock, err := containerfs.AcquireDirLock(a.root)
	if err != nil {
		return claimedTask{}, ActiveLookup{}, wrapOutputFault(ctx, transferfault.OutputOwnership, "lock destination directory", err)
	}
	defer dirLock.Close()

	ctrlDir, err := containerfs.OpenChildDir(a.root, ControlDirName)
	if errors.Is(err, fs.ErrNotExist) {
		return claimedTask{}, ActiveLookup{authority: a, kind: LookupNotFound}, nil
	}
	if err != nil {
		return claimedTask{}, ActiveLookup{}, wrapOutputFault(ctx, transferfault.OutputOwnership, "open control directory", err)
	}
	defer ctrlDir.Close()

	matches, err := a.findAutomaticMatchesLocked(ctx, ctrlDir, match, "select_operation", FailureLookup)
	if err != nil {
		return claimedTask{}, ActiveLookup{}, wrapOutputFault(ctx, transferfault.OutputOwnership, "list control directory", err)
	}
	switch len(matches) {
	case 0:
		return claimedTask{}, ActiveLookup{authority: a, kind: LookupNotFound}, nil
	case 1:
		return a.claimOpUnderDirLock(ctx, ctrlDir, matches[0], false)
	default:
		a.stage = stageStopped
		return claimedTask{}, ActiveLookup{authority: a, kind: LookupAmbiguous}, nil
	}
}

// scanOperationHeadersLocked visits every readable, directory-bound task header
// under ctrlDir while isolating per-operation read failures and ID mismatches
// so one damaged or copied sibling directory never blocks unrelated downloads
// or bypasses task.lock isolation. Non-NotExist failures emit structured trace
// diagnostics for observability.
func (a *Authority) scanOperationHeadersLocked(
	ctx context.Context,
	ctrlDir *containerfs.Dir,
	scanOp string,
	stage FailureStage,
	visit func(taskHeader),
) error {
	names, err := containerfs.ReadDirNames(ctrlDir)
	if err != nil {
		return err
	}
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return err
		}
		opID, ok := isValidOpDirName(name)
		if !ok {
			continue
		}
		opDir, openErr := containerfs.OpenChildDir(ctrlDir, name)
		if openErr != nil {
			if !errors.Is(openErr, fs.ErrNotExist) {
				a.emitSkippedHeaderTrace(scanOp, stage, opID, openErr)
			}
			continue
		}
		header, readErr := readVerifiedJournalHeader(opDir, opID)
		_ = opDir.Close()
		if readErr != nil {
			if errors.Is(readErr, errJournalOperationMismatch) {
				emitTrace(a.diagnostics, traceEvent{
					component:    "session",
					operation:    scanOp,
					decision:     "operation_id_mismatch",
					failed:       true,
					failureStage: stage,
					bindingID:    a.bindingID,
					operationID:  opID,
				})
			} else if !errors.Is(readErr, fs.ErrNotExist) {
				a.emitSkippedHeaderTrace(scanOp, stage, opID, readErr)
			}
			continue
		}
		if !header.CleanupOnly {
			visit(header)
		}
	}
	return nil
}

func (a *Authority) emitSkippedHeaderTrace(
	scanOp string,
	stage FailureStage,
	opID receivecontract.OperationID,
	cause error,
) {
	nativeClass, _ := ClassifyNativeError(cause)
	emitTrace(a.diagnostics, traceEvent{
		component:    "session",
		operation:    scanOp,
		decision:     "skip_unreadable_header",
		failed:       true,
		failureStage: stage,
		nativeClass:  nativeClass,
		bindingID:    a.bindingID,
		operationID:  opID,
	})
}

func selectionMatch(selection transfer.SelectionSpec) func(taskHeader) bool {
	return func(header taskHeader) bool { return header.SelectionDigest == selection.Digest() }
}

// findAutomaticMatchesLocked excludes independent redownloads.
// Callers must hold dirLock on ctrlDir so automatic lookup and creation enforce
// the same uniqueness rule.
func (a *Authority) findAutomaticMatchesLocked(
	ctx context.Context,
	ctrlDir *containerfs.Dir,
	match func(taskHeader) bool,
	scanOp string,
	stage FailureStage,
) ([]receivecontract.OperationID, error) {
	var matches []receivecontract.OperationID
	err := a.scanOperationHeadersLocked(ctx, ctrlDir, scanOp, stage, func(header taskHeader) {
		if !header.Redownload && match(header) {
			matches = append(matches, header.Intent.OperationID())
		}
	})
	if err != nil {
		return nil, err
	}
	return matches, nil
}

// claimOpUnderDirLock opens opID's directory and acquires its non-blocking
// task.lock while dirLock prevents concurrent retirement. Callers release
// ctrlDir and dirLock before replaying state.log so per-task I/O never blocks
// unrelated tasks sharing the destination container.
func (a *Authority) claimOpUnderDirLock(
	ctx context.Context,
	ctrlDir *containerfs.Dir,
	opID receivecontract.OperationID,
	allowNotFound bool,
) (claimedTask, ActiveLookup, error) {
	opDirName := hex.EncodeToString(opID.Bytes())
	opDir, err := containerfs.OpenChildDir(ctrlDir, opDirName)
	if allowNotFound && errors.Is(err, fs.ErrNotExist) {
		a.stage = stageStopped
		return claimedTask{}, ActiveLookup{authority: a, kind: LookupNotFound}, nil
	}
	if err != nil {
		opLabel := "open matched operation"
		if allowNotFound {
			opLabel = "open operation directory"
		}
		return claimedTask{}, ActiveLookup{}, wrapOutputFault(ctx, transferfault.OutputOwnership, opLabel, err)
	}
	if allowNotFound && retiredScratch(opDir, opID) {
		_ = opDir.Close()
		a.stage = stageStopped
		return claimedTask{}, ActiveLookup{authority: a, kind: LookupNotFound}, nil
	}
	taskLock, lockErr := containerfs.AcquireLockFile(opDir, taskLockFileName)
	if errors.Is(lockErr, fs.ErrNotExist) {
		// Do not create task.lock inside an already-emptied operation directory
		// whose final rmdir failed; creating a lock file there would turn a
		// retryable empty cleanup-pending directory into a non-empty unknown entry.
		if empty, emptyErr := isEmptyDir(opDir); emptyErr == nil && empty {
			_ = opDir.Close()
			a.stage = stageStopped
			emitTrace(a.diagnostics, traceEvent{
				component:   "session",
				operation:   "select_operation",
				decision:    "cleanup_pending",
				bindingID:   a.bindingID,
				operationID: opID,
			})
			return claimedTask{}, ActiveLookup{authority: a, kind: LookupNeedsAttention, operationID: opID, attention: AttentionCleanup}, nil
		}
		taskLock, lockErr = containerfs.CreateLockFile(opDir, taskLockFileName, opID.Bytes())
	}
	if errors.Is(lockErr, ErrNamespaceLockBusy) {
		_ = opDir.Close()
		a.stage = stageStopped
		return claimedTask{}, ActiveLookup{authority: a, kind: LookupAlreadyRunning, operationID: opID}, nil
	}
	if lockErr != nil {
		_ = opDir.Close()
		return claimedTask{}, ActiveLookup{}, wrapOutputFault(ctx, transferfault.OutputOwnership, "acquire task lock", lockErr)
	}
	return claimedTask{
		opID:      opID,
		opDirName: opDirName,
		opDir:     opDir,
		taskLock:  taskLock,
	}, ActiveLookup{}, nil
}

// reopenClaimedLocked finishes reopening an operation under a.mu and task.lock
// after dirLock has been released. Full journal replay, torn-tail truncation,
// and compaction stay scoped to the task's own lock.
func (a *Authority) reopenClaimedLocked(
	ctx context.Context,
	claimed claimedTask,
	matches func(taskHeader) bool,
	mismatchIsNotFound bool,
) (ActiveLookup, error) {
	opID, opDirName, opDir, taskLock := claimed.opID, claimed.opDirName, claimed.opDir, claimed.taskLock
	openJournal := a.openJournal
	if openJournal == nil {
		openJournal = openTaskJournal
	}
	journal, err := openJournal(opDir, opID, a.now)
	if err != nil {
		_ = errors.Join(taskLock.Close(), opDir.Close())
		if errors.Is(err, errJournalOperationMismatch) {
			a.stage = stageStopped
			emitTrace(a.diagnostics, traceEvent{
				component:   "session",
				operation:   "select_operation",
				decision:    "operation_id_mismatch",
				bindingID:   a.bindingID,
				operationID: opID,
			})
			return ActiveLookup{authority: a, kind: LookupNeedsAttention, operationID: opID, attention: AttentionOperation}, nil
		}
		if errors.Is(err, errJournalCorrupt) || errors.Is(err, fs.ErrNotExist) {
			a.stage = stageStopped
			return ActiveLookup{authority: a, kind: LookupNeedsAttention, operationID: opID, attention: AttentionOperation}, nil
		}
		return ActiveLookup{}, DiagnoseFailure(FailureOpen, wrapOutputFault(ctx, transferfault.OutputOwnership, "open task journal", err))
	}
	meta := journal.meta()
	if meta.Intent.OperationID() != opID {
		_ = errors.Join(journal.close(), taskLock.Close(), opDir.Close())
		a.stage = stageStopped
		emitTrace(a.diagnostics, traceEvent{
			component:    "session",
			operation:    "select_operation",
			decision:     "operation_id_mismatch",
			bindingID:    a.bindingID,
			operationID:  opID,
			intentDigest: meta.Intent.Digest(),
		})
		return ActiveLookup{authority: a, kind: LookupNeedsAttention, operationID: opID, attention: AttentionOperation}, nil
	}
	if !matches(meta.taskHeader) {
		_ = errors.Join(journal.close(), taskLock.Close(), opDir.Close())
		if mismatchIsNotFound {
			a.stage = stageStopped
			emitTrace(a.diagnostics, traceEvent{
				component:    "session",
				operation:    "select_operation",
				decision:     "selection_mismatch",
				operationID:  meta.Intent.OperationID(),
				intentDigest: meta.Intent.Digest(),
			})
			return ActiveLookup{authority: a, kind: LookupNotFound}, nil
		}
		return ActiveLookup{}, transfer.ErrInvalidOutputBinding
	}
	if meta.cleanupPending() {
		_ = errors.Join(journal.close(), taskLock.Close(), opDir.Close())
		a.stage = stageStopped
		emitTrace(a.diagnostics, traceEvent{
			component:    "session",
			operation:    "select_operation",
			decision:     "cleanup_pending",
			bindingID:    a.bindingID,
			operationID:  meta.Intent.OperationID(),
			intentDigest: meta.Intent.Digest(),
		})
		return ActiveLookup{authority: a, kind: LookupNeedsAttention, operationID: opID, attention: meta.cleanupAttention()}, nil
	}
	if meta.Lifecycle == journalLifecycleAttn && !meta.canRecheckDestination() {
		_ = errors.Join(journal.close(), taskLock.Close(), opDir.Close())
		a.stage = stageStopped
		reason := meta.Attention
		if !reason.Valid() {
			reason = AttentionOperation
		}
		return ActiveLookup{authority: a, kind: LookupNeedsAttention, operationID: opID, attention: reason}, nil
	}

	resDir, ownsRes, err := openReservedResult(a.root, meta)
	if err != nil {
		return a.rejectResultDirectoryLocked(ctx, claimed, journal, meta, err)
	}
	if meta.canRecheckDestination() {
		if err := journal.recordLifecycle(journalLifecycleActive, AttentionNone); err != nil {
			a.stage = stageStopped
			failure := DiagnoseFailure(FailureDurability, wrapOutputFault(ctx, transferfault.OutputStateIO, "restore result reservation", err))
			return ActiveLookup{}, freezeFailure(failure, errors.Join(resDir.Close(), journal.close(), taskLock.Close(), opDir.Close()))
		}
		emitTrace(a.diagnostics, traceEvent{
			component: "session", operation: "reopen_result_directory", decision: "destination_restored",
			bindingID: a.bindingID, operationID: opID, intentDigest: meta.Intent.Digest(),
		})
	}
	op := &Operation{
		authority: a,
		intent:    meta.Intent,
		opDirName: opDirName,
		opDir:     opDir,
		resultDir: resDir,
		ownsRes:   ownsRes,
		taskLock:  taskLock,
		journal:   journal,
	}
	op.refreshNameAdjustments()
	a.operation = op
	a.stage = stageOperationReady
	return ActiveLookup{authority: a, kind: LookupReopened, operation: op}, nil
}

func (a *Authority) rejectResultDirectoryLocked(
	ctx context.Context, claimed claimedTask, journal *taskJournal, meta taskMeta, cause error,
) (ActiveLookup, error) {
	a.stage = stageStopped
	native, _ := ClassifyNativeError(cause)
	event := traceEvent{
		component:    "session",
		operation:    "reopen_result_directory",
		failed:       true,
		failureStage: FailureOpen,
		nativeClass:  native,
		bindingID:    a.bindingID,
		operationID:  claimed.opID,
		intentDigest: meta.Intent.Digest(),
	}
	// Only observed loss of the reservation changes the task. An I/O failure
	// rejects this attempt, leaving the next opener free to verify it again.
	if errors.Is(cause, fs.ErrNotExist) || errors.Is(cause, ErrUnsafeNamespace) {
		event.decision = "destination_conflict"
		emitTrace(a.diagnostics, event)
		if !meta.canRecheckDestination() {
			if err := journal.recordLifecycle(journalLifecycleAttn, AttentionDestination); err != nil {
				event.decision = "record_attention_failed"
				event.failureStage = FailureDurability
				event.nativeClass, _ = ClassifyNativeError(err)
				emitTrace(a.diagnostics, event)
			}
		}
		_ = errors.Join(journal.close(), claimed.taskLock.Close(), claimed.opDir.Close())
		return ActiveLookup{authority: a, kind: LookupNeedsAttention, operationID: claimed.opID, attention: AttentionDestination}, nil
	}
	event.decision = "destination_unavailable"
	code := transferfault.OutputStateIO
	if native == NativeErrorSharingViolation {
		code = transferfault.OutputFileAlreadyActive
	}
	emitTrace(a.diagnostics, event)
	failure := DiagnoseFailure(FailureOpen, wrapOutputFault(ctx, code, "reopen result directory", cause))
	return ActiveLookup{}, freezeFailure(failure, errors.Join(journal.close(), claimed.taskLock.Close(), claimed.opDir.Close()))
}

// A restored directory can resolve a destination conflict. No other attention
// reason, and no mere name match, grants permission to revive a task.
func (meta taskMeta) canRecheckDestination() bool {
	return meta.Lifecycle == journalLifecycleAttn && meta.Attention == AttentionDestination &&
		(meta.ResultRoot.Method == rootByNativeID || meta.ResultRoot.Method == rootByMarker)
}

func openReservedResult(root *containerfs.Dir, meta taskMeta) (*containerfs.Dir, bool, error) {
	res, ok := meta.Intent.MaterializationPlan().DestinationReservation()
	if !ok || res.IsZero() {
		return nil, false, ErrUnsafeNamespace
	}
	switch res.EntryKind() {
	case receivecontract.ContainerEntrySingleFile:
		return root, false, nil
	case receivecontract.ContainerEntryResultRoot:
		dir, err := containerfs.OpenChildDir(root, res.PhysicalName())
		if err != nil {
			return nil, false, err
		}
		if err := meta.ResultRoot.verify(dir, res); err != nil {
			return nil, false, errors.Join(err, dir.Close())
		}
		return dir, true, nil
	default:
		return nil, false, ErrUnsafeNamespace
	}
}

func (a *Authority) OpenOperation(ctx context.Context, op *Operation) (transfer.DirectTreeSession, error) {
	if a == nil || op == nil || ctx == nil {
		return nil, DiagnoseFailure(FailureOpen, transfer.ErrInvalidOutputBinding)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed || a.operation != op || op.closed || op.completed || op.opened {
		return nil, DiagnoseFailure(FailureOpen, transfer.ErrInvalidOutputBinding)
	}
	session, err := newSession(a, op)
	if err != nil {
		return nil, DiagnoseFailure(FailureOpen, err)
	}
	op.opened = true
	emitTrace(a.diagnostics, traceEvent{
		component:    "session",
		operation:    "admit_destination",
		decision:     "admitted",
		bindingID:    a.bindingID,
		operationID:  op.intent.OperationID(),
		intentDigest: op.intent.Digest(),
		sessionID:    session.sessionID,
		capabilities: a.caps,
	})
	return session, nil
}

func (a *Authority) Close() error {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return nil
	}
	a.closed = true
	op := a.operation
	root := a.root
	a.operation = nil
	a.admission = nil
	a.root = nil
	a.pending = nil
	a.stage = stageStopped
	a.mu.Unlock()

	var err error
	if op != nil {
		err = errors.Join(err, op.closeResources())
	}
	if root != nil {
		err = errors.Join(err, root.Close())
	}
	return DiagnoseFailure(FailureClose, err)
}
