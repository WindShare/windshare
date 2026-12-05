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
	cursor, rawOpenErr := discovery.run.job.catalog.OpenDirectoryPages(ctx, discovery.request.directory)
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

func (discovery *incrementalDirectoryDiscovery) replayRetainedPages(
	ctx context.Context,
	admission DirectoryAdmission,
	materialization MaterializedDirectoryClaim,
	phase generationReplayPhase,
) (bool, error) {
	if phase == replayGenerationDirectories && len(discovery.retainedPages) > 1 {
		// Reclaim pages without discoverable subdirectories before descending
		// into early children so file-only trailing pages cannot starve descendants.
		discovery.releasePagesWithoutDiscoverableDirectories()
	}
	selectedSubtree := false
	// Free each page as soon as its final replay pass finishes so later
	// subdirectories on the same directory share the reclaimed stack budget.
	releaseAfterPage := phase == replayGenerationDirectories || !discovery.needsDirectoryReplay()
	for index := range discovery.retainedPages {
		if err := context.Cause(ctx); err != nil {
			return false, fault.FromCancellation(ctx, err)
		}
		page := discovery.retainedPages[index]
		if page.ShareInstance().IsZero() {
			continue
		}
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

func (discovery *incrementalDirectoryDiscovery) releasePagesWithoutDiscoverableDirectories() {
	for index, page := range discovery.retainedPages {
		if page.ShareInstance().IsZero() {
			continue
		}
		if !discovery.pageHasDiscoverableDirectory(page) {
			discovery.releaseRetainedPage(index)
		}
	}
}

func (discovery *incrementalDirectoryDiscovery) pageHasDiscoverableDirectory(page catalog.CatalogPage) bool {
	for entryIndex := 0; entryIndex < page.EntryCount(); entryIndex++ {
		entry, exists := page.Entry(uint32(entryIndex))
		if !exists {
			continue
		}
		directory, isDirectory := entry.DirectoryID()
		if !isDirectory {
			continue
		}
		path, err := appendOutputPath(discovery.request.path, entry.Name())
		if err != nil {
			// Preserve malformed entries so replayPage surfaces the integrity fault.
			return true
		}
		selected := discovery.run.job.rules.DirectorySelectedAt(
			directory, path, discovery.request.selected,
		)
		if discovery.childNeedsDiscovery(directory, path, selected) {
			return true
		}
	}
	return false
}

func (discovery *incrementalDirectoryDiscovery) matchesReplayPage(
	page catalog.CatalogPage,
	pageIndex uint32,
	commitment catalog.PageCommitment,
	terminal bool,
) bool {
	omitted := uint64(0)
	if terminal {
		omitted = discovery.omittedCount
	}
	return page.ShareInstance() == discovery.run.job.share &&
		page.DirectoryID() == discovery.request.directory &&
		page.Generation() == discovery.generation &&
		page.PageIndex() == pageIndex &&
		page.Commitment() == commitment &&
		page.Terminal() == terminal && page.OmittedCount() == omitted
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
	path, err := appendOutputPath(discovery.request.path, entry.Name())
	if err != nil {
		return false, catalogIntegrityFailure(ErrCatalogIdentity)
	}
	if file, isFile := entry.FileID(); isFile {
		if phase != replayGenerationFiles {
			return false, nil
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
	selected := discovery.run.job.rules.DirectorySelectedAt(
		directory, path, discovery.request.selected,
	)
	if !discovery.run.job.rules.ShouldDiscoverDirectoryAt(directory, path, selected) {
		return false, nil
	}
	request := incrementalDirectoryRequest{
		directory: directory, path: path, modified: entry.ModifiedTime(),
		selected: selected, parentAdmission: admission,
		parentMaterialization: materialization,
	}
	switch discovery.request.mode {
	case incrementalDiscoveryOpaqueProbe:
		if selected {
			return true, nil
		}
		request.mode = incrementalDiscoveryOpaqueProbe
		request.parentAdmission = DirectoryAdmission{}
		return discovery.run.discoverIncrementalDirectory(ctx, discovery.queue, request)
	case incrementalDiscoveryOpaqueMaterialization:
		if selected {
			request.mode = incrementalDiscoveryStandard
			return discovery.run.discoverIncrementalDirectory(ctx, discovery.queue, request)
		}
		evidence, retained := discovery.run.opaqueEvidence(directory)
		if !retained {
			return false, nil
		}
		request.mode = incrementalDiscoveryOpaqueMaterialization
		request.expectedEvidence = evidence
		return discovery.run.discoverIncrementalDirectory(ctx, discovery.queue, request)
	default:
		if !selected && discovery.run.job.rules.requiresOpaqueSelectionSearch() {
			return discovery.run.discoverOpaqueSelectionBranch(ctx, discovery.queue, request)
		}
		return discovery.run.discoverIncrementalDirectory(ctx, discovery.queue, request)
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
				return discovery.run.recordSelectedProjectionRejection(projection)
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
