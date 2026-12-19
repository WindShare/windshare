// Package transfer coordinates receiver-scoped file-local block demand across
// authenticated protocol lanes.
package transfer

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/content"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/session/protocolsession"
	"github.com/windshare/windshare/core/transfer/catalogwalk"
	"github.com/windshare/windshare/core/transfer/fault"
	transferlanes "github.com/windshare/windshare/core/transfer/lanes"
	"github.com/windshare/windshare/core/transfer/ordinaryoutput"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/core/transfer/revisionwait"
)

const (
	DefaultOutputSettlementTimeout = 30 * time.Second
	MaximumOutputSettlementTimeout = 5 * time.Minute
	DefaultTransferQueueCapacity   = 8
	MaximumTransferQueueCapacity   = 256

	// Per-directory hard validation limits enforced by catalogwalk.Limits
	// (exceeding them fails the directory with ErrGenerationReplayBudget).
	// Byte-limited pages need not be full, so defaultGenerationMetadataBytes
	// caps cumulative authenticated metadata bytes independently of page count.
	DefaultGenerationReplayPages   = catalog.MaxDirectoryEntries
	defaultGenerationMetadataBytes = 256 << 20
	MaximumGenerationReplayPages   = catalog.MaxDirectoryEntries

	// defaultMultiPageReplayCacheBytes is the soft in-memory page cache budget
	// shared across active multi-page directories on the recursion stack.
	// Single-page generations always reuse page 0 without consuming this budget
	// because streaming replay already holds one page per active stack frame;
	// oversized multi-page generations fall back to commitment-verified streaming
	// without failing the directory.
	defaultMultiPageReplayCacheBytes uint64 = 1 << 20
)

var (
	ErrInvalidTransferJob        = errors.New("transfer job configuration is invalid")
	ErrTransferJobRun            = errors.New("transfer job may only run once")
	ErrCatalogIdentity           = errors.New("catalog snapshot does not match the requested share and directory")
	ErrRevisionIdentity          = errors.New("opened revision does not match the selected catalog file")
	ErrOutputContract            = errors.New("output session violated its file transaction contract")
	ErrCatalogRootEntriesOmitted = errors.New("catalog synthetic root omitted selected entries")
	ErrCatalogCursorContract     = errors.New("catalog reader returned no page cursor")
	ErrOutputPublishBlocked      = errors.New("output publication is blocked by an existing final path")
	ErrOutputQuarantined         = errors.New("output file needs manual ownership review")
	ErrOutputRetired             = errors.New("output file retirement completed without content transfer")
	ErrGenerationReplayBudget    = errors.New("transfer generation replay page budget exceeded")
	ErrFrozenSourceDrift         = errors.New("authenticated source no longer matches the frozen output anchor")
	ErrRevisionWaitUnavailable   = errors.New("authenticated revision capacity wait policy is unavailable")
	errRangeReaderContract       = errors.New("range reader violated its requested output interval")
)

type DirectTreeOutcome uint8

const (
	DirectTreeOutcomeSuccess DirectTreeOutcome = iota + 1
	DirectTreeOutcomePartial
	DirectTreeOutcomePaused
	DirectTreeOutcomeFailed
)

// TransferInterruption is the closed, command-facing reason that caller
// authority ended a job. Keeping it separate from Fault prevents an expected
// local stop from being misreported as an unknown collaborator failure.
type TransferInterruption uint8

const (
	TransferInterruptionCanceled TransferInterruption = iota + 1
	TransferInterruptionDeadline
)

func (interruption TransferInterruption) Valid() bool {
	return interruption >= TransferInterruptionCanceled && interruption <= TransferInterruptionDeadline
}

// SelectionFailureReason is the closed, authoritative reason explicit
// selection targets did not all resolve against a complete catalog. Keeping it
// separate from SelectionResolutionFailure ensures error values remain
// diagnostic only and cannot be spoofed to alter settlement or automatic
// scratch retirement.
type SelectionFailureReason uint8

const (
	SelectionFailureTargetMissing SelectionFailureReason = iota + 1
)

func (reason SelectionFailureReason) Valid() bool {
	return reason == SelectionFailureTargetMissing
}

type FailureStage uint8

const (
	FailureDirectoryDiscovery FailureStage = iota + 1
	FailureOutputAdmission
	FailureDirectoryOutput
	FailureRevisionOpen
	FailureRevisionIdentity
	FailureBlockTransfer
	FailureFileOutput
)

type DirectoryJobFailure struct {
	DirectoryID catalog.DirectoryID
	Path        string
	Stage       FailureStage
	Cause       error
	// Fault is the policy value captured when the collaborator returned. Cause is
	// diagnostic only and cannot be reinterpreted as settlement authority.
	Fault fault.Fault
}

type FileJobFailure struct {
	FileID            catalog.FileID
	Path              string
	Stage             FailureStage
	Cause             error
	Fault             fault.Fault
	Interruption      TransferInterruption
	Settlement        FileSettlement
	SettlementFailure error
	SettlementFault   fault.Fault
}

// RevisionCleanupFailure is diagnostic ownership settlement, independent of
// whether authenticated file content was published successfully.
type RevisionCleanupFailure struct {
	FileID       catalog.FileID
	Path         string
	Cause        error
	Fault        fault.Fault
	Interruption TransferInterruption
}

// FileOutcomeSummary is the bounded command-facing projection of per-file run
// outcomes across output settlements, skipped historical deliveries, and
// isolated pre-admission failures where the job continues past a file. It
// intentionally carries counts rather than paths or checkpoint facts so
// consumers can report provenance without retaining a second manifest.
//
// PausedFiles counts files whose output transaction paused (FilePaused,
// including readmitted files falling back to their prior paused settlement).
// FailedFiles counts files that failed without publishing or pausing an output
// transaction: retired output transactions (FileFailed) and isolated
// pre-admission failures where the job continues past the file. Pre-admission
// errors that stop or pause the job leave the file uncounted.
type FileOutcomeSummary struct {
	DownloadedFiles          uint64
	ResumedFiles             uint64
	PreviouslyPublishedFiles uint64
	PausedFiles              uint64
	CollisionFiles           uint64
	FailedFiles              uint64
	ItemBlockedFiles         uint64
	RevisionConflictFiles    uint64
	CheckpointInvalidFiles   uint64
	OwnedObjectUnknownFiles  uint64
	ModifiedTimeWarnings     uint64
}

func (summary FileOutcomeSummary) PublishedFiles() uint64 {
	published, _ := checkedAdd(summary.DownloadedFiles, summary.ResumedFiles)
	published, _ = checkedAdd(published, summary.PreviouslyPublishedFiles)
	return published
}

// sourceDriftAccounting records exact, retention-independent failure and
// rejected-anchor counts at recording time so link viability does not depend
// on bounded diagnostic retention slices.
type sourceDriftAccounting struct {
	recorded                  bool
	saturated                 bool
	failedFiles               uint64
	sourceChangedFiles        uint64
	failedDirectories         uint64
	staleDirectories          uint64
	rejectedAnchorDirectories uint64
	rejectedAnchorFiles       uint64
}

func (a *sourceDriftAccounting) add(target *uint64, delta uint64) {
	if sum, ok := checkedAdd(*target, delta); ok {
		*target = sum
		return
	}
	*target = ^uint64(0)
	a.saturated = true
}

func (a *sourceDriftAccounting) recordFileFailure(pureSourceChanged bool) {
	a.add(&a.failedFiles, 1)
	if pureSourceChanged {
		a.add(&a.sourceChangedFiles, 1)
	}
}

func (a *sourceDriftAccounting) recordDirectoryFailure(staleDiscovery bool) {
	a.add(&a.failedDirectories, 1)
	if staleDiscovery {
		a.add(&a.staleDirectories, 1)
	}
}

func (a *sourceDriftAccounting) recordRejectedAnchor(isDirectory bool, suppressedFiles uint64) {
	if isDirectory {
		a.add(&a.rejectedAnchorDirectories, 1)
	}
	a.add(&a.rejectedAnchorFiles, suppressedFiles)
}

type JobResult struct {
	Outcome                        DirectTreeOutcome
	Settlement                     DirectTreeSettlement
	TransferJobID                  TransferJobID
	ReceiveIntentDigest            ReceiveIntentDigest
	ReceiveIntent                  ReceiveIntent
	Progress                       ReceiveProgressSnapshot
	Directories                    []DirectoryJobFailure
	Files                          []FileJobFailure
	OmittedDirectoryFailures       uint64
	OmittedFileFailures            uint64
	RevisionCleanupFailures        []RevisionCleanupFailure
	OmittedRevisionCleanupFailures uint64
	// SelectionResolutionFailure preserves the diagnostic selection-resolution
	// error separately from bounded item diagnostics; SelectionFailureReason is
	// the authoritative settlement value.
	SelectionResolutionFailure error
	SelectionFailureReason     SelectionFailureReason
	// MissingSelections is sorted by canonical target path and only populated
	// when complete discovery proves an explicit path selection is missing.
	MissingSelections []MissingSelection
	// SourceDriftFailure preserves the first semantic drift outcome even when its
	// per-file or per-directory diagnostic is omitted by the retention budget.
	SourceDriftFailure      error
	SourceDriftFault        fault.Fault
	sourceDrift             sourceDriftAccounting
	SucceededFiles          uint64
	TerminationCause        error
	TerminationFault        fault.Fault
	TerminationInterruption TransferInterruption
	SettlementFailure       error
	SettlementFault         fault.Fault
	SettlementInterruption  TransferInterruption
}

type CatalogReader interface {
	// A cursor owns one authenticated generation and releases every page before
	// advancing. Mode declares whether the consumer may pause between pages
	// (PageReadOnDemand) or drains the generation continuously (PageReadContinuous).
	// Implementations must be safe for concurrent directory cursors.
	OpenDirectoryPages(context.Context, catalog.DirectoryID, catalog.PageReadMode) (catalog.DirectoryPageCursor, error)
}

// RevisionHandle identifies a receiver-owned reading lifetime, never a wire lease.
type RevisionHandle [16]byte

func (handle RevisionHandle) IsZero() bool { return handle == RevisionHandle{} }

type OpenedRevision struct {
	Handle     RevisionHandle
	Descriptor content.FileRevisionDescriptor
}

func NewOpenedRevision(handle RevisionHandle, descriptor content.FileRevisionDescriptor) (OpenedRevision, error) {
	if handle.IsZero() || descriptor.ShareInstance().IsZero() || descriptor.FileID().IsZero() || descriptor.FileRevision().IsZero() {
		return OpenedRevision{}, ErrRevisionIdentity
	}
	return OpenedRevision{Handle: handle, Descriptor: descriptor}, nil
}

// RevisionClient must support releasing distinct handles concurrently with
// other releases, OpenRevision, and reads on other handles. TransferJob stops
// using each handle before handing it back to the client.
type RevisionClient interface {
	// A direct DownloadDeferred signals that no OPEN was issued. Retry
	// admission on wakeup, including after a session replacement.
	OpenRevision(context.Context, catalog.FileID) (OpenedRevision, error)
	// ReleaseRevision relinquishes local ownership even on a canceled context.
	// Remote confirmation must respect the caller's cancellation and deadline.
	ReleaseRevision(context.Context, RevisionHandle) error
}

type RangeReader interface {
	// Reads may overlap ReleaseRevision on other handles.
	// A direct RevisionReopenedError fences reads of the previous descriptor.
	// Each handle remains bound to its opened descriptor until ReleaseRevision;
	// readmission acquires a fresh handle through RevisionClient.OpenRevision.
	ReadRange(context.Context, RevisionHandle, content.FileRevisionDescriptor, content.Range, RangeSink) error
}

type SessionIdentity interface {
	ProtocolSessionID() protocolsession.ProtocolSessionID
}

// TransferSession distinguishes the current generation used for new requests
// from the one that owns a handle after its last read.
type TransferSession interface {
	SessionIdentity
	RevisionSessionID(RevisionHandle) protocolsession.ProtocolSessionID
	// TryReserveReleaseOverlap reserves room to overlap the next OPEN with cleanup.
	// A nil return requires inline release. Otherwise the caller returns the
	// reservation once the RELEASE finishes, including on timeout or cancellation.
	TryReserveReleaseOverlap(protocolsession.ProtocolSessionID) func()
}

type TransferJobConfig struct {
	// ReceiveIntent and JobID are established before construction so a job can
	// never open a materialization namespace before destination confirmation or
	// change either stable operation identity or per-run trace identity.
	ReceiveIntent ReceiveIntent
	JobID         TransferJobID
	// Standalone jobs without an authenticated protocol session leave this nil.
	Session TransferSession
	// FileQueueCapacity bounds discovery-to-output buffering. A full queue
	// deliberately blocks the catalog walk instead of buffering an unbounded
	// whole-tree selection.
	FileQueueCapacity int
	// GenerationReplayPages bounds the commitments retained while authenticating
	// one directory before its entries are replayed through FileQueueCapacity.
	GenerationReplayPages int
	Catalog               CatalogReader
	Revisions             RevisionClient
	Blocks                RangeReader
	Materializer          DirectTreeMaterializer
	SettlementTimeout     time.Duration
	Diagnostics           diagnostics.Sink
	// RevisionWait is required only for runtimes that can produce authenticated
	// CapacitySignal values. Keeping it explicit prevents generic quota errors
	// from silently acquiring retry authority.
	RevisionWait *revisionwait.Config
}

type TransferJob struct {
	share                     catalog.ShareInstance
	root                      catalog.DirectoryID
	rules                     SelectionRules
	intent                    ReceiveIntent
	jobID                     TransferJobID
	session                   TransferSession
	selectionSpec             SelectionSpec
	catalog                   CatalogReader
	revisions                 RevisionClient
	blocks                    RangeReader
	outputAuthority           DirectTreeMaterializer
	settlementTimeout         time.Duration
	queueCapacity             int
	multiPageReplayCacheBytes uint64
	catalogWalkLimits         catalogwalk.Limits
	projector                 ordinaryoutput.ArtifactPathProjector
	coordinates               directTreeCoordinateProjector
	diagnostics               diagnostics.Sink
	revisionWait              *revisionwait.Waiter
	progress                  receiveProgressTracker

	mu      sync.Mutex
	started bool
}

func NewTransferJob(config TransferJobConfig) (*TransferJob, error) {
	intent := config.ReceiveIntent
	if intent.IsZero() || intent.MaterializationPlan().Kind() != receivecontract.PlanDirectTree ||
		config.JobID.IsZero() ||
		config.Catalog == nil || config.Revisions == nil || config.Blocks == nil || config.Materializer == nil ||
		config.SettlementTimeout < 0 || config.SettlementTimeout > MaximumOutputSettlementTimeout ||
		config.FileQueueCapacity < 0 || config.FileQueueCapacity > MaximumTransferQueueCapacity ||
		config.GenerationReplayPages < 0 || config.GenerationReplayPages > MaximumGenerationReplayPages {
		return nil, ErrInvalidTransferJob
	}
	timeout := config.SettlementTimeout
	if timeout == 0 {
		timeout = DefaultOutputSettlementTimeout
	}
	queueCapacity := config.FileQueueCapacity
	if queueCapacity == 0 {
		queueCapacity = DefaultTransferQueueCapacity
	}
	replayPageCapacity := config.GenerationReplayPages
	if replayPageCapacity == 0 {
		replayPageCapacity = DefaultGenerationReplayPages
	}
	selection := intent.SelectionSpec()
	if selection.IsZero() {
		return nil, ErrInvalidTransferJob
	}
	projector, err := OrdinaryOutputArtifactPathProjector(intent)
	if err != nil {
		return nil, ErrInvalidTransferJob
	}
	coordinates, err := newDirectTreeCoordinateProjector(intent)
	if err != nil || coordinates.artifact != projector {
		return nil, ErrInvalidTransferJob
	}
	walkLimits, ok := catalogwalk.NewLimits(
		uint32(replayPageCapacity),
		catalog.MaxDirectoryEntries,
		min(uint64(replayPageCapacity)*(catalog.CatalogPageMemoryOverhead+catalog.MaxCatalogPayloadBytes), defaultGenerationMetadataBytes),
	)
	if !ok {
		return nil, ErrInvalidTransferJob
	}
	var revisionWait *revisionwait.Waiter
	if config.RevisionWait != nil {
		revisionWait, err = revisionwait.NewWaiter(*config.RevisionWait)
		if err != nil {
			return nil, errors.Join(ErrInvalidTransferJob, err)
		}
	}
	return &TransferJob{
		share: intent.ShareInstance(), root: intent.SyntheticRoot(), rules: intent.SelectionRules(),
		intent: intent, jobID: config.JobID, session: config.Session,
		selectionSpec: selection,
		catalog:       config.Catalog, revisions: config.Revisions, blocks: config.Blocks,
		outputAuthority:           config.Materializer,
		settlementTimeout:         timeout,
		queueCapacity:             queueCapacity,
		multiPageReplayCacheBytes: defaultMultiPageReplayCacheBytes,
		catalogWalkLimits:         walkLimits, projector: projector, coordinates: coordinates,
		diagnostics: config.Diagnostics, revisionWait: revisionWait, progress: newReceiveProgressTracker(),
	}, nil
}

func (j *TransferJob) Progress() ReceiveProgressSnapshot { return j.progress.snapshotValue() }

func (j *TransferJob) JobID() TransferJobID         { return j.jobID }
func (j *TransferJob) ReceiveIntent() ReceiveIntent { return j.intent }
func (j *TransferJob) ReceiveIntentDigest() ReceiveIntentDigest {
	return j.intent.Digest()
}

// ProgressSnapshots coalesces updates for prompt connection-size admission.
// Presentation and trace sampling should poll Progress at their own cadence.
func (j *TransferJob) ProgressSnapshots() <-chan ReceiveProgressSnapshot { return j.progress.Updates() }

func (j *TransferJob) Run(ctx context.Context) JobResult {
	j.mu.Lock()
	if j.started {
		j.mu.Unlock()
		failure := fault.DependencyContract(ErrTransferJobRun)
		return JobResult{Outcome: DirectTreeOutcomePaused, TransferJobID: j.jobID,
			ReceiveIntentDigest: j.intent.Digest(), ReceiveIntent: j.intent,
			Progress: j.Progress(), TerminationCause: failure,
			TerminationFault: failure.Fault()}
	}
	j.started = true
	j.mu.Unlock()
	if observer, ok := j.blocks.(interface {
		ObserveRemainingWork(func() transferlanes.RemainingWork) func()
	}); ok {
		defer observer.ObserveRemainingWork(func() transferlanes.RemainingWork {
			progress := j.Progress()
			var remaining uint64
			if progress.DiscoveredBytes > progress.CompletedBytes() {
				remaining = progress.DiscoveredBytes - progress.CompletedBytes()
			}
			return transferlanes.RemainingWork{Bytes: remaining, Known: progress.CountersExact && progress.Discovery == DiscoveryComplete}
		})()
	}

	runContext, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	state, err := newJobRun(j, ctx)
	if err != nil {
		failure := fault.DependencyContract(err)
		j.failUnstartedDiscovery()
		return JobResult{
			Outcome: DirectTreeOutcomePaused, TransferJobID: j.jobID,
			ReceiveIntentDigest: j.intent.Digest(), ReceiveIntent: j.intent,
			Progress: j.Progress(), TerminationCause: failure,
			TerminationFault: failure.Fault(),
		}
	}
	if cause := context.Cause(runContext); cause != nil {
		state.terminationCause = fault.FromCancellation(runContext, cause)
		j.failUnstartedDiscovery()
		return state.finish(ctx)
	}
	if failure := j.admitRunOutput(runContext, state); failure != nil {
		state.terminationCause = failure
		j.failUnstartedDiscovery()
		return state.finish(ctx)
	}

	fileQueue := make(chan transferQueueItem, j.queueCapacity)
	workerErr := make(chan *fault.BoundaryError, 1)
	workerDone := make(chan struct{})
	go state.transferQueueWorker(runContext, fileQueue, cancel, workerErr, workerDone)
	j.trace(TransferLifecycleTrace{
		Stage: TransferDiscoveryStarted, TransferJobID: j.jobID, ReceiveIntentDigest: j.intent.Digest(),
		Discovery: DiscoveryOpen,
	})
	discoveryFailure := fault.Require(state.discoverIncremental(runContext, fileQueue))
	return state.completeDiscovery(ctx, runContext, cancel, fileQueue, workerErr, workerDone, discoveryFailure)
}

func (j *TransferJob) admitRunOutput(ctx context.Context, state *jobRun) *fault.BoundaryError {
	j.trace(TransferLifecycleTrace{
		Stage: TransferAdmissionStarted, TransferJobID: j.jobID, ReceiveIntentDigest: j.intent.Digest(),
	})
	output, rawOutputErr := j.outputAuthority.OpenDirectTree(ctx, j.intent)
	failure := fault.Require(normalizeOutputBoundary(ctx, rawOutputErr))
	if output != nil {
		bindingFailure := fault.Require(validateDirectTreeSession(j.intent, output))
		if bindingFailure != nil {
			// A foreign session is not authority to mutate, even for cleanup or pause.
			// Prefer the binding failure over a simultaneous adapter error because the
			// returned capability cannot safely participate in any later settlement.
			failure = bindingFailure
		} else {
			// A collaborator can cross a durable mutation boundary before reporting an
			// error. Retaining only an exactly bound capability lets finish request a
			// stable pause without touching another operation's namespace.
			state.output = output
			state.admitted = true
		}
	} else if failure == nil {
		failure = fault.Require(validateDirectTreeSession(j.intent, nil))
	}
	if failure != nil {
		j.trace(TransferLifecycleTrace{
			Stage: TransferAdmissionCompleted, TransferJobID: j.jobID,
			ReceiveIntentDigest: j.intent.Digest(), Fault: failure.Fault(), Failed: true,
		})
		return failure
	}
	if history, ok := output.(ResumeHistory); ok {
		saved := history.SavedProgress()
		j.progress.beginResume(saved)
		if saved != (SavedProgress{}) {
			state.history = history
		}
	}
	j.trace(TransferLifecycleTrace{
		Stage: TransferAdmissionCompleted, TransferJobID: j.jobID,
		ReceiveIntentDigest: j.intent.Digest(), OutputSessionID: output.SessionID(),
	})
	return nil
}

func (j *TransferJob) failUnstartedDiscovery() {
	// Consumers must observe one terminal discovery transition even when output
	// admission fails before the catalog can safely be opened.
	j.progress.failDiscovery()
	j.progress.finishDiscovery()
	j.progress.closeUpdates()
}

func (r *jobRun) completeDiscovery(
	ctx context.Context,
	runContext context.Context,
	cancel context.CancelCauseFunc,
	fileQueue chan transferQueueItem,
	workerErr <-chan *fault.BoundaryError, workerDone <-chan struct{},
	discoveryFailure *fault.BoundaryError) JobResult {
	workerCause := fault.ContextCause(runContext)
	workerInterruptedDiscovery := (workerCause != nil && (workerCause == discoveryFailure || (discoveryFailure != nil && discoveryFailure.Canceled()))) ||
		(discoveryFailure != nil && discoveryFailure.Canceled())
	discoveryIncomplete := discoveryFailure != nil &&
		(!workerInterruptedDiscovery || !r.catalogTraversalComplete)
	if discoveryFailure != nil {
		if discoveryIncomplete {
			r.job.progress.failDiscovery()
		}
		r.terminationCause = discoveryFailure
		cancel(discoveryFailure)
	}
	if !discoveryIncomplete && !r.discoveryFailed {
		missing := r.pathResolution.Finish()
		if missingErr := r.job.rules.missingTargetsError(
			missing, r.matchedDirectories, r.matchedFiles,
		); missingErr != nil {
			// Absence proven by a complete catalog is a closed selection result,
			// not a resumable transport or output failure.
			r.selectionFailureReason = SelectionFailureTargetMissing
			r.selectionResolutionFailure = missingErr
			r.missingSelections = missing
		}
	}
	r.job.progress.finishDiscovery()
	progress := r.job.Progress()
	r.job.trace(TransferLifecycleTrace{
		Stage: TransferDiscoveryCompleted, TransferJobID: r.job.jobID,
		ReceiveIntentDigest: r.job.intent.Digest(),
		Discovery:           progress.Discovery, ConnectionSizeClass: progress.ConnectionSizeClass(),
		Fault: fault.Join(
			discoveryCompletionFault(discoveryFailure, discoveryIncomplete), r.discoveryFaultSnapshot(),
		),
		Interruption: closedLifecycleInterruption(discoveryFailure),
		Failed:       discoveryIncomplete || r.discoveryFailed,
	})
	close(fileQueue)
	<-workerDone
	// A worker error aborts runContext, which may cause active discovery to exit
	// with a generic cancellation failure. Once the worker finishes, adopt its
	// concrete failure as the primary root cause instead of keeping the cancellation symptom.
	select {
	case workerFailure := <-workerErr:
		if r.terminationCause == nil || r.terminationCause.Canceled() || workerInterruptedDiscovery {
			r.terminationCause = workerFailure
			cancel(workerFailure)
		} else {
			r.terminationCause = fault.Merge(r.terminationCause, workerFailure)
		}
	default:
	}
	r.job.progress.closeUpdates()
	return r.finish(ctx)
}

func discoveryCompletionFault(
	failure *fault.BoundaryError, incomplete bool,
) fault.Fault {
	if !incomplete {
		return fault.Fault{}
	}
	return failure.Fault()
}

func (job *TransferJob) protocolSessionID() protocolsession.ProtocolSessionID {
	if job.session == nil {
		return protocolsession.ProtocolSessionID{}
	}
	return job.session.ProtocolSessionID()
}
