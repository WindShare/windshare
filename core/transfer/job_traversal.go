package transfer

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/transfer/fault"
	"github.com/windshare/windshare/core/transfer/ordinaryoutput"
	"github.com/windshare/windshare/core/transfer/receivecontract"
)

const (
	maximumCatalogNodeClaims       = catalog.DefaultShareCommittedEntries + 1
	MaximumOpaqueSelectionEvidence = MaxSelectionRuleOverrides * catalog.MaxPathDepth
)

const (
	MaximumRetainedJobFailures      = 4_096
	MaximumRetainedFailurePathBytes = uint64(1) << 20
)

var (
	ErrNodeLedgerBudget              = errors.New("transfer node identity ledger budget exceeded")
	ErrNodeLedgerState               = errors.New("transfer node identity ledger state is invalid")
	ErrOpaqueSelectionEvidenceBudget = errors.New("transfer opaque selection evidence budget exceeded")
)

type directTreeRootKind uint8

const (
	directTreeNoRoot directTreeRootKind = iota + 1
	directTreeDirectoryAnchor
	directTreeSyntheticRoot
)

type directTreeRootExpectation struct {
	kind      directTreeRootKind
	directory catalog.DirectoryID
	path      string
}

type directTreeCoordinateProjector struct {
	intentDigest ReceiveIntentDigest
	artifact     ordinaryoutput.ArtifactPathProjector
	root         directTreeRootExpectation
}

func newDirectTreeCoordinateProjector(intent ReceiveIntent) (directTreeCoordinateProjector, error) {
	if intent.IsZero() || intent.MaterializationPlan().Kind() != receivecontract.PlanDirectTree {
		return directTreeCoordinateProjector{}, ErrInvalidDirectoryAdmission
	}
	artifact, err := OrdinaryOutputArtifactPathProjector(intent)
	if err != nil {
		return directTreeCoordinateProjector{}, err
	}
	tree, ok := intent.ArtifactSpec().DirectoryTree()
	if !ok {
		return directTreeCoordinateProjector{}, ErrInvalidDirectoryAdmission
	}
	var root directTreeRootExpectation
	switch tree.Kind() {
	case receivecontract.DirectoryTreeSingleFile:
		root = directTreeRootExpectation{kind: directTreeNoRoot}
	case receivecontract.DirectoryTreeResultRoot:
		resultRoot, ok := tree.ResultRoot()
		if !ok {
			return directTreeCoordinateProjector{}, ErrInvalidDirectoryAdmission
		}
		if resultRoot.AnchorKind() == receivecontract.ResultRootDirectoryAnchor {
			root = directTreeRootExpectation{
				kind: directTreeDirectoryAnchor, directory: resultRoot.DirectoryID(), path: resultRoot.Name(),
			}
		} else {
			root = directTreeRootExpectation{
				kind: directTreeSyntheticRoot, directory: intent.SyntheticRoot(), path: resultRoot.Name(),
			}
		}
	default:
		return directTreeCoordinateProjector{}, ErrInvalidDirectoryAdmission
	}
	return directTreeCoordinateProjector{
		intentDigest: intent.Digest(),
		artifact:     artifact,
		root:         root,
	}, nil
}

func (projector directTreeCoordinateProjector) projectDirectory(
	source AuthenticatedSourceDirectory,
	role ordinaryoutput.SourceNodeRole,
) (ordinaryoutput.ArtifactPathProjection, MaterializationDirectory, bool, error) {
	node, err := OrdinaryOutputSourceNode(
		catalog.NodeKindDirectory, source.DirectoryID, catalog.FileID{}, source.SourcePath, role,
	)
	if err != nil {
		return ordinaryoutput.ArtifactPathProjection{}, MaterializationDirectory{}, false, err
	}
	projection := projector.artifact.Project(node)
	switch projection.Kind() {
	case ordinaryoutput.ArtifactReject, ordinaryoutput.ArtifactTraverseOnly:
		return projection, MaterializationDirectory{}, false, nil
	case ordinaryoutput.ArtifactMaterialize:
		artifactPath, ok := projection.ArtifactPath()
		if !ok {
			return ordinaryoutput.ArtifactPathProjection{}, MaterializationDirectory{}, false, ErrInvalidOutputBinding
		}
		path, pathErr := projector.directoryPath(source, artifactPath)
		if pathErr != nil {
			return ordinaryoutput.ArtifactPathProjection{}, MaterializationDirectory{}, false, pathErr
		}
		directory, directoryErr := NewMaterializationDirectory(
			source.DirectoryID, source.Generation, path, source.ParentAdmission, source.ModifiedTime,
		)
		return projection, directory, directoryErr == nil, directoryErr
	default:
		return ordinaryoutput.ArtifactPathProjection{}, MaterializationDirectory{}, false, ErrInvalidOutputBinding
	}
}

func (projector directTreeCoordinateProjector) directoryPath(
	source AuthenticatedSourceDirectory,
	artifact ordinaryoutput.ArtifactPath,
) (MaterializationRootRelativePath, error) {
	if source.ParentAdmission.IsZero() {
		root := projector.root
		if root.kind == directTreeNoRoot || source.DirectoryID != root.directory {
			return MaterializationRootRelativePath{}, ErrInvalidDirectoryAdmission
		}
		return NewMaterializationRootRelativePath(root.path)
	}
	return NewMaterializationRootRelativePath(joinMaterializationPath(
		source.ParentAdmission.Path(), pathLeaf(artifact.String()),
	))
}

func (projector directTreeCoordinateProjector) projectFile(
	sourcePath ordinaryoutput.SourceCatalogPath,
	file catalog.FileID,
	parent MaterializationFileParent,
) (ordinaryoutput.ArtifactPath, MaterializationRootRelativePath, error) {
	node, err := OrdinaryOutputSourceNode(
		catalog.NodeKindFile, catalog.DirectoryID{}, file, sourcePath, ordinaryoutput.SourceNodeSelected,
	)
	if err != nil || !parent.valid() {
		return ordinaryoutput.ArtifactPath{}, MaterializationRootRelativePath{}, ErrInvalidOutputBinding
	}
	artifact, materialized := projector.artifact.Project(node).ArtifactPath()
	if !materialized {
		return ordinaryoutput.ArtifactPath{}, MaterializationRootRelativePath{}, ErrInvalidOutputBinding
	}
	var relative string
	switch parent.Kind() {
	case MaterializationFileParentReference:
		if projector.root.kind != directTreeNoRoot {
			return ordinaryoutput.ArtifactPath{}, MaterializationRootRelativePath{}, ErrInvalidOutputBinding
		}
		relative = artifact.String()
	case MaterializationFileParentDirectory:
		relative = joinMaterializationPath(parent.Admission().Path(), pathLeaf(artifact.String()))
	default:
		return ordinaryoutput.ArtifactPath{}, MaterializationRootRelativePath{}, ErrInvalidOutputBinding
	}
	path, err := NewMaterializationRootRelativePath(relative)
	return artifact, path, err
}

func joinMaterializationPath(parent, leaf string) string {
	if parent == "" {
		return leaf
	}
	return parent + "/" + leaf
}

func pathLeaf(path string) string {
	if _, leaf, found := strings.CutLast(path, "/"); found {
		return leaf
	}
	return path
}

func sourceCatalogPath(path string) (ordinaryoutput.SourceCatalogPath, error) {
	if path == "" {
		return ordinaryoutput.EmptySourceCatalogPath(), nil
	}
	return ordinaryoutput.NewSourceCatalogPath(path)
}

type opaqueSelectionEvidence struct {
	generation catalog.DirectoryGeneration
	terminal   catalog.PageCommitment
}

type plannedFile struct {
	file                        catalog.FileID
	sourcePath                  ordinaryoutput.SourceCatalogPath
	artifactPath                ordinaryoutput.ArtifactPath
	materializationRelativePath MaterializationRootRelativePath
	expectedSize                uint64
	modified                    catalog.ModifiedTime
	parentDirectory             catalog.DirectoryID
	parentGeneration            catalog.DirectoryGeneration
	parent                      MaterializationFileParent
	selectionDecision           FileSelectionDecision
}

func (plan plannedFile) failurePath() string { return plan.artifactPath.String() }

type transferQueueItemKind uint8

const (
	transferQueueFile transferQueueItemKind = iota + 1
	transferQueueDirectoryFinalization
)

type transferQueueItem struct {
	kind      transferQueueItemKind
	file      plannedFile
	admission DirectoryAdmission
	enqueued  <-chan struct{}
}

type nodeLedgerCheckpoint int

type nodeIdentityLedger struct {
	claims map[catalog.NodeID]struct{}
	order  []catalog.NodeID
	limit  int
}

func newNodeIdentityLedger(limit int) (nodeIdentityLedger, error) {
	if limit <= 0 {
		return nodeIdentityLedger{}, ErrNodeLedgerState
	}
	return nodeIdentityLedger{
		claims: make(map[catalog.NodeID]struct{}),
		limit:  limit,
	}, nil
}

type jobRun struct {
	job *TransferJob
	// callerCtx retains the outer Run(ctx) authority so remote lease release
	// follows caller cancellation/deadlines rather than internal runContext stops.
	callerCtx                      context.Context
	output                         DirectTreeSession
	failureMu                      sync.Mutex
	directories                    []DirectoryJobFailure
	files                          []FileJobFailure
	revisionCleanupFailures        []RevisionCleanupFailure
	omittedRevisionCleanupFailures uint64
	failurePathBytes               uint64
	omittedDirectories             uint64
	omittedFiles                   uint64
	sourceDrift                    sourceDriftAccounting
	sourceDriftFailure             *fault.BoundaryError
	terminationCause               *fault.BoundaryError
	settlementFailure              *fault.BoundaryError
	settlement                     DirectTreeSettlement
	admitted                       bool
	needsAttention                 bool
	selectionResolutionFailure     error
	selectionFailureReason         SelectionFailureReason
	missingSelectionPaths          []string
	missingSelectionOmissions      map[string]SelectionOmission
	matchedPaths                   map[string]struct{}
	matchedDirectories             map[catalog.DirectoryID]struct{}
	matchedFiles                   map[catalog.FileID]struct{}
	unmatchedOpaqueTargets         int
	activeDirectories              map[catalog.DirectoryID]struct{}
	discoveryFailed                bool
	discoveryFault                 fault.Fault
	catalogTraversalComplete       bool
	rootGeneration                 catalog.DirectoryGeneration
	replayCacheRemaining           uint64
	// This sender-authenticity ledger covers every discovered catalog node,
	// including nodes never admitted to output. Destination-mutation claims belong
	// exclusively behind DirectTreeSession and must never be merged into this ledger.
	nodeLedger              nodeIdentityLedger
	opaqueSelectionEvidence map[catalog.DirectoryID]opaqueSelectionEvidence
	// pathAncestors and omittingDirectories record the existing entries on the
	// way to path targets and the listed ones whose generation omitted children,
	// so a proven missing target can name the folder where the sender skipped items.
	pathAncestors       map[string]struct{}
	omittingDirectories map[string]uint64
}

func newJobRun(job *TransferJob, callerCtx context.Context) (*jobRun, error) {
	if job == nil || job.root.IsZero() {
		return nil, ErrNodeLedgerState
	}
	ledger, err := newNodeIdentityLedger(maximumCatalogNodeClaims)
	if err != nil {
		return nil, err
	}
	run := &jobRun{
		job:                    job,
		callerCtx:              callerCtx,
		matchedPaths:           make(map[string]struct{}),
		matchedDirectories:     make(map[catalog.DirectoryID]struct{}),
		matchedFiles:           make(map[catalog.FileID]struct{}),
		unmatchedOpaqueTargets: job.rules.selectedOpaqueTargetCount(),
		activeDirectories:      make(map[catalog.DirectoryID]struct{}),
		replayCacheRemaining:   job.multiPageReplayCacheBytes,
		nodeLedger:             ledger,
	}
	run.pathAncestors, run.omittingDirectories = make(map[string]struct{}), make(map[string]uint64)
	if job.rules.requiresOpaqueSelectionSearch() {
		run.opaqueSelectionEvidence = make(map[catalog.DirectoryID]opaqueSelectionEvidence)
	}
	if err := run.claimNode(job.root.NodeID()); err != nil {
		return nil, err
	}
	return run, nil
}

func (r *jobRun) matchSelectedDirectory(directory catalog.DirectoryID) {
	if !r.job.rules.isSelectedDirectoryTarget(directory) {
		return
	}
	if _, matched := r.matchedDirectories[directory]; matched {
		return
	}
	r.matchedDirectories[directory] = struct{}{}
	if r.unmatchedOpaqueTargets > 0 {
		r.unmatchedOpaqueTargets--
	}
}

func (r *jobRun) matchSelectedFile(file catalog.FileID) {
	if !r.job.rules.isSelectedFileTarget(file) {
		return
	}
	if _, matched := r.matchedFiles[file]; matched {
		return
	}
	r.matchedFiles[file] = struct{}{}
	if r.unmatchedOpaqueTargets > 0 {
		r.unmatchedOpaqueTargets--
	}
}

func (r *jobRun) allOpaqueSelectionTargetsMatched() bool {
	return r.job.rules.requiresOpaqueSelectionSearch() && r.unmatchedOpaqueTargets == 0
}

func (r *jobRun) retainOpaqueSelectionEvidence(
	directory catalog.DirectoryID,
	evidence opaqueSelectionEvidence,
) error {
	if directory.IsZero() || evidence.generation.IsZero() || evidence.terminal.IsZero() ||
		r.opaqueSelectionEvidence == nil {
		return fault.DependencyContract(ErrNodeLedgerState)
	}
	if retained, exists := r.opaqueSelectionEvidence[directory]; exists {
		if retained != evidence {
			return catalogIntegrityFailure(ErrCatalogIdentity)
		}
		return nil
	}
	if len(r.opaqueSelectionEvidence) >= MaximumOpaqueSelectionEvidence {
		return resourceBudgetFailure(ErrOpaqueSelectionEvidenceBudget)
	}
	r.opaqueSelectionEvidence[directory] = evidence
	return nil
}

func (r *jobRun) opaqueEvidence(
	directory catalog.DirectoryID,
) (opaqueSelectionEvidence, bool) {
	evidence, retained := r.opaqueSelectionEvidence[directory]
	return evidence, retained
}

// claimNode records identity before selection rules are applied. Catalog NodeID
// is kind-neutral, so this closes both duplicate-entry and file/directory alias
// attacks before any output authority is granted.
func (r *jobRun) claimNode(identity catalog.NodeID) error {
	return r.nodeLedger.claim(identity)
}

func (ledger *nodeIdentityLedger) claim(identity catalog.NodeID) error {
	if identity.IsZero() {
		return catalogIntegrityFailure(ErrCatalogIdentity)
	}
	if _, exists := ledger.claims[identity]; exists {
		return catalogIntegrityFailure(ErrCatalogIdentity)
	}
	if len(ledger.order) >= ledger.limit {
		// Once the bounded ledger is full, uniqueness is no longer provable for
		// the remaining catalog suffix and discovery must fail closed.
		return resourceBudgetFailure(ErrNodeLedgerBudget)
	}
	ledger.claims[identity] = struct{}{}
	ledger.order = append(ledger.order, identity)
	return nil
}

func (r *jobRun) checkpointClaims() nodeLedgerCheckpoint {
	return r.nodeLedger.checkpoint()
}

func (ledger *nodeIdentityLedger) checkpoint() nodeLedgerCheckpoint {
	return nodeLedgerCheckpoint(len(ledger.order))
}

// rollbackClaims releases only an isolated directory suffix. An authenticated
// sibling remains claimed, while a discarded generation cannot exhaust the
// bounded ledger or poison a later independent branch that reuses its NodeID.
func (r *jobRun) rollbackClaims(checkpoint nodeLedgerCheckpoint) error {
	return r.nodeLedger.rollback(checkpoint)
}

func (ledger *nodeIdentityLedger) rollback(checkpoint nodeLedgerCheckpoint) error {
	keep := int(checkpoint)
	if keep < 0 || keep > len(ledger.order) {
		return ErrNodeLedgerState
	}
	for _, identity := range ledger.order[keep:] {
		delete(ledger.claims, identity)
	}
	ledger.order = ledger.order[:keep]
	return nil
}

func (r *jobRun) isolateIncrementalFailure(
	ctx context.Context,
	checkpoint nodeLedgerCheckpoint,
	directory catalog.DirectoryID,
	path string,
	err error,
) error {
	propagated, _ := fault.Admit(err)
	if cause := fault.ContextCause(ctx); cause != nil && cause == propagated {
		// A worker can stop the whole job with a file-local settlement fault.
		// Propagating that stop cannot invalidate authenticated catalog authority.
		return cause
	}
	if recordErr := r.recordDiscoveryFailure(directory, path, err); recordErr != nil {
		if directory == r.job.root && path == "" && !isJobTerminalError(recordErr) {
			return catalogIntegrityFailure(err)
		}
		return recordErr
	}
	if directory == r.job.root && path == "" {
		// The synthetic root is the session's catalog authority. Without an
		// authenticated terminal generation, no durable namespace may settle.
		r.rootGeneration = catalog.DirectoryGeneration{}
		if rollbackErr := r.rollbackClaims(checkpoint); rollbackErr != nil {
			return fault.DependencyContract(rollbackErr)
		}
		return catalogIntegrityFailure(err)
	}
	if rollbackErr := r.rollbackClaims(checkpoint); rollbackErr != nil {
		return fault.DependencyContract(rollbackErr)
	}
	return nil
}

func (r *jobRun) recordDiscoveryFailure(directory catalog.DirectoryID, path string, err error) error {
	if isJobTerminalError(err) || !isDirectoryDiscoveryFailure(err) {
		return err
	}
	r.job.progress.failDiscovery()
	r.discoveryFailed = true
	r.recordDirectoryFailure(DirectoryJobFailure{
		DirectoryID: directory, Path: path, Stage: FailureDirectoryDiscovery, Cause: err,
	})
	return nil
}

func isDirectoryDiscoveryFailure(err error) bool {
	return lifecyclePolicyFor(err).directoryDiscovery()
}

func (r *jobRun) recordDirectoryFailure(failure DirectoryJobFailure) {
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
	if r.reserveFailurePath(failure.Path) {
		r.directories = append(r.directories, failure)
	} else if r.omittedDirectories != ^uint64(0) {
		r.omittedDirectories++
	}
	r.failureMu.Unlock()
}

func (r *jobRun) discoveryFaultSnapshot() fault.Fault {
	r.failureMu.Lock()
	defer r.failureMu.Unlock()
	return r.discoveryFault
}

func (r *jobRun) recordFileFailure(failure FileJobFailure) {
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
	if r.reserveFailurePath(failure.Path) {
		r.files = append(r.files, failure)
	} else if r.omittedFiles != ^uint64(0) {
		r.omittedFiles++
	}
	r.failureMu.Unlock()
}

func (r *jobRun) reserveFailurePath(path string) bool {
	if len(r.directories)+len(r.files)+len(r.revisionCleanupFailures) >= MaximumRetainedJobFailures {
		return false
	}
	pathBytes := uint64(len(path))
	if pathBytes > MaximumRetainedFailurePathBytes-r.failurePathBytes {
		return false
	}
	r.failurePathBytes += pathBytes
	return true
}

func (r *jobRun) retainSourceDriftFailure(cause error) {
	failure, ok := fault.Admit(cause)
	if r.sourceDriftFailure == nil && ok && lifecyclePolicyFor(failure).sourceDrift() {
		r.sourceDriftFailure = failure
	}
}

func (r *jobRun) failureSnapshot() (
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

func appendOutputPath(parent, name string) (string, error) {
	path := name
	if parent != "" {
		path = strings.Join([]string{parent, name}, "/")
	}
	return catalog.CanonicalPath(path)
}
