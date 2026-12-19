package transfer

import (
	"context"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/transfer/fault"
	"github.com/windshare/windshare/core/transfer/ordinaryoutput"
)

func (discovery *incrementalDirectoryDiscovery) needsFileReplay() bool {
	return discovery.request.mode != incrementalDiscoveryOpaqueProbe &&
		discovery.selection.files != 0
}

func (discovery *incrementalDirectoryDiscovery) needsDirectoryReplay() bool {
	if !discovery.descendantDiscoveryPending {
		return false
	}
	if discovery.request.mode == incrementalDiscoveryOpaqueProbe {
		return !discovery.run.allOpaqueSelectionTargetsMatched()
	}
	return true
}

func (discovery *incrementalDirectoryDiscovery) needsReplay() bool {
	return discovery.needsFileReplay() || discovery.needsDirectoryReplay()
}

// replayGeneration turns terminal catalog evidence into bounded work.
// Single-page generations and multi-page generations that fit within the shared
// active-stack budget replay directly from already-authenticated pages without
// extra network round-trips; oversized multi-page generations reopen a streaming
// cursor and verify each page commitment so large directories stay O(1) pages
// in memory. Empty phases proven absent during the terminal walk are skipped in
// both paths.
func (discovery *incrementalDirectoryDiscovery) replayGeneration(
	ctx context.Context,
	admission DirectoryAdmission,
	materialization MaterializedDirectoryClaim,
) (bool, error) {
	defer discovery.releaseRetainedPages()
	if err := context.Cause(ctx); err != nil {
		return false, fault.FromCancellation(ctx, err)
	}
	if discovery.request.mode == incrementalDiscoveryOpaqueProbe {
		return discovery.replayOpaqueSelectionProbe(ctx)
	}
	selectedSubtree := discovery.request.selected || discovery.selection.files != 0
	if discovery.needsFileReplay() {
		phaseSelected, err := discovery.replayGenerationPhase(
			ctx, admission, materialization, replayGenerationFiles,
		)
		if err != nil {
			return false, err
		}
		selectedSubtree = selectedSubtree || phaseSelected
	}
	if discovery.needsDirectoryReplay() {
		phaseSelected, err := discovery.replayGenerationPhase(
			ctx, admission, materialization, replayGenerationDirectories,
		)
		if err != nil {
			return false, err
		}
		selectedSubtree = selectedSubtree || phaseSelected
	}
	return selectedSubtree, nil
}

func (discovery *incrementalDirectoryDiscovery) replayOpaqueSelectionProbe(
	ctx context.Context,
) (bool, error) {
	selectedSubtree := discovery.opaqueSelectionFound
	if discovery.needsDirectoryReplay() {
		phaseSelected, err := discovery.replayGenerationPhase(
			ctx, DirectoryAdmission{}, MaterializedDirectoryClaim{}, replayGenerationDirectories,
		)
		if err != nil {
			return false, err
		}
		selectedSubtree = selectedSubtree || phaseSelected
	}
	// Root admission owns the output namespace even when a complete search
	// proves that every explicit target is absent. Descendant evidence remains
	// limited to branches that actually contain selected nodes.
	if !selectedSubtree && discovery.request.path != "" {
		return false, nil
	}
	evidence := opaqueSelectionEvidence{
		generation: discovery.generation,
		terminal:   discovery.commitments[len(discovery.commitments)-1],
	}
	if err := discovery.run.retainOpaqueSelectionEvidence(discovery.request.directory, evidence); err != nil {
		return false, err
	}
	return true, nil
}

type generationReplayPhase uint8

const (
	replayGenerationFiles generationReplayPhase = iota + 1
	replayGenerationDirectories
)

func (discovery *incrementalDirectoryDiscovery) replayGenerationPhase(
	ctx context.Context,
	admission DirectoryAdmission,
	materialization MaterializedDirectoryClaim,
	phase generationReplayPhase,
) (selected bool, resultErr error) {
	if len(discovery.retainedPages) != 0 {
		return discovery.replayRetainedPages(ctx, admission, materialization, phase)
	}
	cursor, rawOpenErr := discovery.run.job.catalog.OpenDirectoryPages(ctx, discovery.request.directory, catalog.PageReadOnDemand)
	err := normalizeCatalogBoundary(ctx, rawOpenErr)
	if err != nil {
		return false, discovery.handleReplayFailure(ctx, err)
	}
	if cursor == nil {
		return false, fault.DependencyContract(ErrCatalogCursorContract)
	}
	defer func() {
		closeErr := normalizeCatalogBoundary(context.Background(), cursor.Close())
		if closeErr != nil {
			closeErr = discovery.handleReplayFailure(context.Background(), closeErr)
		}
		resultErr = fault.JoinErrors(resultErr, closeErr)
	}()

	selectedSubtree := false
	for index, commitment := range discovery.commitments {
		page, ok, rawNextErr := cursor.Next(ctx)
		err := normalizeCatalogBoundary(ctx, rawNextErr)
		if err != nil {
			return false, discovery.handleReplayFailure(ctx, err)
		}
		terminal := index == len(discovery.commitments)-1
		if !ok || !discovery.matchesReplayPage(page, uint32(index), commitment, terminal) {
			return false, catalogIntegrityFailure(ErrCatalogIdentity)
		}
		pageSelected, replayErr := discovery.replayPage(ctx, page, admission, materialization, phase)
		if replayErr != nil {
			return false, replayErr
		}
		selectedSubtree = selectedSubtree || pageSelected
		if discovery.request.mode == incrementalDiscoveryOpaqueProbe &&
			discovery.run.allOpaqueSelectionTargetsMatched() {
			return selectedSubtree, nil
		}
	}
	return selectedSubtree, nil
}

type retainedChildDirectory struct {
	directory catalog.DirectoryID
	name      string
	modified  catalog.ModifiedTime
}

func retainedChildDirectoryMemoryBytes(child retainedChildDirectory) uint64 {
	return uint64(catalog.CatalogEntryMemoryOverhead + catalog.CatalogNameMemoryOverhead + len(child.name))
}

// Keep the slice based at the start of its allocation. Reslicing from the
// front would hide consumed slots from cap while still pinning them across
// recursive calls.
type pendingChildDirectories struct {
	owner   *incrementalDirectoryDiscovery
	entries []retainedChildDirectory
	head    int
}

func (pending *pendingChildDirectories) remaining() int {
	return len(pending.entries) - pending.head
}

func (pending *pendingChildDirectories) pop() retainedChildDirectory {
	child := pending.entries[pending.head]
	pending.entries[pending.head] = retainedChildDirectory{}
	pending.head++

	// Descending can keep this frame live for an entire subtree. Halving
	// bounds unused storage while keeping total copying linear in the width.
	remaining := pending.remaining()
	switch {
	case remaining == 0:
		pending.entries = nil
		pending.head = 0
	case remaining <= cap(pending.entries)/2:
		tail := make([]retainedChildDirectory, remaining)
		copy(tail, pending.entries[pending.head:])
		pending.entries = tail
		pending.head = 0
	}
	pending.owner.releaseDebitedReplayCacheBytes(retainedChildDirectoryMemoryBytes(child))
	return child
}

// joinValidatedChildPath joins an already-canonical parent path with a catalog
// entry name that already passed appendOutputPath during acceptEntry, avoiding
// redundant full-path splitting and Unicode NFC passes on retained pages.
func joinValidatedChildPath(parent, name string) string {
	if parent == "" {
		return name
	}
	return parent + "/" + name
}

func (discovery *incrementalDirectoryDiscovery) replayRetainedPages(
	ctx context.Context,
	admission DirectoryAdmission,
	materialization MaterializedDirectoryClaim,
	phase generationReplayPhase,
) (bool, error) {
	if phase == replayGenerationDirectories && len(discovery.retainedPages) > 1 {
		return discovery.replayRetainedDirectories(ctx, admission, materialization)
	}
	selectedSubtree := false
	// Free each page as soon as its final replay pass finishes so later work
	// does not retain already-consumed pages on the active stack.
	releaseAfterPage := phase == replayGenerationDirectories || !discovery.needsDirectoryReplay()
	for index := range discovery.retainedPages {
		if err := context.Cause(ctx); err != nil {
			return false, fault.FromCancellation(ctx, err)
		}
		page := discovery.retainedPages[index]
		pageSelected, err := discovery.replayPage(ctx, page, admission, materialization, phase)
		if err != nil {
			return false, err
		}
		if releaseAfterPage {
			discovery.releaseRetainedPage(index)
		}
		selectedSubtree = selectedSubtree || pageSelected
		if discovery.request.mode == incrementalDiscoveryOpaqueProbe &&
			discovery.run.allOpaqueSelectionTargetsMatched() {
			return selectedSubtree, nil
		}
	}
	return selectedSubtree, nil
}

func (discovery *incrementalDirectoryDiscovery) replayRetainedDirectories(
	ctx context.Context,
	admission DirectoryAdmission,
	materialization MaterializedDirectoryClaim,
) (bool, error) {
	defer discovery.releaseRetainedPages()
	// Phase 2 only consumes discoverable subdirectories. Compacting them out of
	// multi-page snapshots releases all dead file entries, unselected directories,
	// and page overhead back to descendants before recursing into the first child.
	pending := discovery.compactRetainedDirectories()
	selectedSubtree := false
	for pending.remaining() != 0 {
		if err := context.Cause(ctx); err != nil {
			return false, fault.FromCancellation(ctx, err)
		}
		child := pending.pop()
		path := joinValidatedChildPath(discovery.request.path, child.name)
		childSelected, err := discovery.dispatchChildDirectory(ctx, child, path, admission, materialization)
		if err != nil {
			return false, err
		}
		selectedSubtree = selectedSubtree || childSelected
		if discovery.request.mode == incrementalDiscoveryOpaqueProbe &&
			discovery.run.allOpaqueSelectionTargetsMatched() {
			return selectedSubtree, nil
		}
	}
	return selectedSubtree, nil
}

func (discovery *incrementalDirectoryDiscovery) compactRetainedDirectories() pendingChildDirectories {
	var children []retainedChildDirectory
	var retainedBytes uint64
	for _, page := range discovery.retainedPages {
		for entryIndex := 0; entryIndex < page.EntryCount(); entryIndex++ {
			entry, _ := page.Entry(uint32(entryIndex))
			directory, isDirectory := entry.DirectoryID()
			if !isDirectory {
				continue
			}
			path := joinValidatedChildPath(discovery.request.path, entry.Name())
			if !discovery.planChildDirectory(directory, path).needsDiscovery() {
				continue
			}
			child := retainedChildDirectory{
				directory: directory,
				name:      entry.Name(),
				modified:  entry.ModifiedTime(),
			}
			children = append(children, child)
			retainedBytes += retainedChildDirectoryMemoryBytes(child)
		}
	}
	discovery.replaceRetainedPagesWithCompactedBytes(retainedBytes)
	return pendingChildDirectories{owner: discovery, entries: children}
}

func (discovery *incrementalDirectoryDiscovery) matchesReplayPage(
	page catalog.CatalogPage,
	pageIndex uint32,
	commitment catalog.PageCommitment,
	terminal bool,
) bool {
	return page.ShareInstance() == discovery.run.job.share &&
		page.DirectoryID() == discovery.request.directory &&
		page.Generation() == discovery.generation &&
		page.PageIndex() == pageIndex &&
		page.Commitment() == commitment &&
		page.Terminal() == terminal && page.OmittedCount() == discovery.omittedCount
}

func (discovery *incrementalDirectoryDiscovery) replayPage(
	ctx context.Context,
	page catalog.CatalogPage,
	admission DirectoryAdmission,
	materialization MaterializedDirectoryClaim,
	phase generationReplayPhase,
) (bool, error) {
	selectedSubtree := false
	for entryIndex := 0; entryIndex < page.EntryCount(); entryIndex++ {
		if err := context.Cause(ctx); err != nil {
			return false, fault.FromCancellation(ctx, err)
		}
		entry, exists := page.Entry(uint32(entryIndex))
		if !exists {
			return false, catalogIntegrityFailure(ErrCatalogIdentity)
		}
		selected, err := discovery.replayEntry(ctx, entry, admission, materialization, phase)
		if err != nil {
			return false, err
		}
		selectedSubtree = selectedSubtree || selected
		if discovery.request.mode == incrementalDiscoveryOpaqueProbe &&
			discovery.run.allOpaqueSelectionTargetsMatched() {
			return selectedSubtree, nil
		}
	}
	return selectedSubtree, nil
}

func (discovery *incrementalDirectoryDiscovery) replayEntry(
	ctx context.Context,
	entry catalog.Entry,
	admission DirectoryAdmission,
	materialization MaterializedDirectoryClaim,
	phase generationReplayPhase,
) (bool, error) {
	if file, isFile := entry.FileID(); isFile {
		if phase != replayGenerationFiles {
			return false, nil
		}
		path, err := appendOutputPath(discovery.request.path, entry.Name())
		if err != nil {
			return false, catalogIntegrityFailure(ErrCatalogIdentity)
		}
		if !discovery.run.job.rules.FileSelectedAt(file, path, discovery.request.selected) {
			return false, nil
		}
		return true, discovery.enqueueReplayFile(ctx, entry, file, path, admission, materialization)
	}
	directory, isDirectory := entry.DirectoryID()
	if !isDirectory {
		return false, catalogIntegrityFailure(ErrCatalogIdentity)
	}
	if phase != replayGenerationDirectories {
		return false, nil
	}
	path, err := appendOutputPath(discovery.request.path, entry.Name())
	if err != nil {
		return false, catalogIntegrityFailure(ErrCatalogIdentity)
	}
	return discovery.dispatchChildDirectory(
		ctx,
		retainedChildDirectory{
			directory: directory,
			name:      entry.Name(),
			modified:  entry.ModifiedTime(),
		},
		path,
		admission,
		materialization,
	)
}

type childDirectoryDiscoveryKind uint8

const (
	childDirectorySkip childDirectoryDiscoveryKind = iota
	childDirectoryStandard
	childDirectoryOpaqueBranch
	childDirectoryOpaqueProbe
	childDirectoryOpaqueMaterialization
)

// childDirectoryDiscoveryPlan is the single decision shared by terminal-walk
// summarization, Phase 2 compaction, and directory replay dispatch so skipping
// and executing descendant discovery cannot drift apart.
type childDirectoryDiscoveryPlan struct {
	kind             childDirectoryDiscoveryKind
	selected         bool
	expectedEvidence opaqueSelectionEvidence
}

func (plan childDirectoryDiscoveryPlan) needsDiscovery() bool {
	return plan.kind != childDirectorySkip
}

func (discovery *incrementalDirectoryDiscovery) planChildDirectory(
	directory catalog.DirectoryID,
	path string,
) childDirectoryDiscoveryPlan {
	selected := discovery.run.job.rules.DirectorySelectedAt(
		directory, path, discovery.request.selected,
	)
	switch discovery.request.mode {
	case incrementalDiscoveryOpaqueProbe:
		if selected {
			// Directly selected directories are already recorded via
			// opaqueSelectionFound and never descend during probe mode.
			return childDirectoryDiscoveryPlan{selected: true}
		}
		return childDirectoryDiscoveryPlan{kind: childDirectoryOpaqueProbe}
	case incrementalDiscoveryOpaqueMaterialization:
		if selected {
			return childDirectoryDiscoveryPlan{kind: childDirectoryStandard, selected: true}
		}
		evidence, retained := discovery.run.opaqueEvidence(directory)
		if !retained {
			return childDirectoryDiscoveryPlan{}
		}
		return childDirectoryDiscoveryPlan{
			kind:             childDirectoryOpaqueMaterialization,
			expectedEvidence: evidence,
		}
	default:
		if !discovery.run.job.rules.ShouldDiscoverDirectoryAt(directory, path, selected) {
			return childDirectoryDiscoveryPlan{}
		}
		if !selected && discovery.run.job.rules.requiresOpaqueSelectionSearch() {
			return childDirectoryDiscoveryPlan{kind: childDirectoryOpaqueBranch}
		}
		return childDirectoryDiscoveryPlan{kind: childDirectoryStandard, selected: selected}
	}
}

func (discovery *incrementalDirectoryDiscovery) dispatchChildDirectory(
	ctx context.Context,
	child retainedChildDirectory,
	path string,
	admission DirectoryAdmission,
	materialization MaterializedDirectoryClaim,
) (bool, error) {
	plan := discovery.planChildDirectory(child.directory, path)
	if !plan.needsDiscovery() {
		return false, nil
	}
	request := incrementalDirectoryRequest{
		directory:             child.directory,
		path:                  path,
		modified:              child.modified,
		selected:              plan.selected,
		parentAdmission:       admission,
		parentMaterialization: materialization,
	}
	switch plan.kind {
	case childDirectoryOpaqueProbe:
		request.mode = incrementalDiscoveryOpaqueProbe
		request.parentAdmission = DirectoryAdmission{}
		request.parentMaterialization = MaterializedDirectoryClaim{}
		return discovery.run.discoverIncrementalDirectory(ctx, discovery.queue, request)
	case childDirectoryOpaqueMaterialization:
		request.mode = incrementalDiscoveryOpaqueMaterialization
		request.expectedEvidence = plan.expectedEvidence
		return discovery.run.discoverIncrementalDirectory(ctx, discovery.queue, request)
	case childDirectoryOpaqueBranch:
		return discovery.run.discoverOpaqueSelectionBranch(ctx, discovery.queue, request)
	case childDirectoryStandard:
		request.mode = incrementalDiscoveryStandard
		return discovery.run.discoverIncrementalDirectory(ctx, discovery.queue, request)
	default:
		return false, fault.DependencyContract(ErrNodeLedgerState)
	}
}

func (discovery *incrementalDirectoryDiscovery) enqueueReplayFile(
	ctx context.Context,
	entry catalog.Entry,
	file catalog.FileID,
	path string,
	admission DirectoryAdmission,
	parentMaterialization MaterializedDirectoryClaim,
) error {
	sourcePath, err := ordinaryoutput.NewSourceCatalogPath(path)
	if err != nil {
		return fault.DependencyContract(err)
	}
	parentSourcePath, err := sourceCatalogPath(discovery.request.path)
	if err != nil {
		return fault.DependencyContract(err)
	}
	var parent MaterializationFileParent
	if admission.IsZero() {
		parent, err = NewReferenceMaterializationFileParent(
			discovery.request.directory, discovery.generation, parentSourcePath,
		)
	} else {
		parent, err = NewDirectoryMaterializationFileParent(
			discovery.request.directory, discovery.generation, parentSourcePath,
			admission, parentMaterialization,
		)
	}
	if err != nil {
		return fault.DependencyContract(err)
	}
	artifactPath, materializationRelativePath, projectionErr :=
		discovery.run.job.coordinates.projectFile(sourcePath, file, parent)
	if projectionErr != nil {
		node, nodeErr := OrdinaryOutputSourceNode(
			catalog.NodeKindFile, catalog.DirectoryID{}, file, sourcePath, ordinaryoutput.SourceNodeSelected,
		)
		if nodeErr == nil {
			projection := discovery.run.job.projector.Project(node)
			if projection.Kind() == ordinaryoutput.ArtifactReject {
				return discovery.run.recordSelectedProjectionRejection(projection, false, 1)
			}
		}
		return fault.DependencyContract(projectionErr)
	}
	plan := plannedFile{
		file: file, sourcePath: sourcePath, artifactPath: artifactPath,
		materializationRelativePath: materializationRelativePath,
		expectedSize:                entry.ExpectedSize(), modified: entry.ModifiedTime(),
		parentDirectory: discovery.request.directory, parentGeneration: discovery.generation,
		parent:            parent,
		selectionDecision: discovery.run.job.rules.selectedFileDecision(file, path),
	}
	enqueued := make(chan struct{})
	select {
	case discovery.queue <- transferQueueItem{kind: transferQueueFile, file: plan, enqueued: enqueued}:
		discovery.run.traceFileLifecycle(TransferFileEnqueued, plan, nil)
		close(enqueued)
		return nil
	case <-ctx.Done():
		return fault.FromCancellation(ctx, context.Cause(ctx))
	}
}

func (discovery *incrementalDirectoryDiscovery) handleReplayFailure(ctx context.Context, err error) error {
	propagated, _ := fault.Admit(err)
	if cause := fault.ContextCause(ctx); cause != nil && cause == propagated {
		// Root replay can observe a worker's stop before its own next catalog call.
		// Preserve that cause instead of treating its local scope as catalog damage.
		return cause
	}
	recorded := discovery.run.recordDiscoveryFailure(
		discovery.request.directory, discovery.request.path, err,
	)
	if recorded != nil {
		if discovery.request.path == "" && !isJobTerminalError(recorded) {
			return catalogIntegrityFailure(err)
		}
		return recorded
	}
	if discovery.request.path == "" {
		return catalogIntegrityFailure(err)
	}
	// Authentication already committed the ledger claims. A replay-only branch
	// failure must not release identities that queued prefix work still owns.
	return nil
}
