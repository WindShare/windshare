package browsecache

import (
	"fmt"

	"github.com/windshare/windshare/core/catalog"
)

func validatePageIdentity(directory catalog.DirectoryID, page catalog.CatalogPage) error {
	if page.ShareInstance().IsZero() ||
		page.DirectoryID() != directory ||
		page.Generation().IsZero() ||
		page.PageCount() == 0 ||
		page.Commitment().IsZero() ||
		page.PageIndex() >= page.PageCount() ||
		(page.PageIndex() == 0) != page.Previous().IsZero() {
		return fmt.Errorf("%w: fetched page %d violates generation invariants", catalog.ErrPageSequence, page.PageIndex())
	}
	return nil
}

func validatePageContinuation(prev, next catalog.CatalogPage) error {
	if next.ShareInstance() != prev.ShareInstance() ||
		next.DirectoryID() != prev.DirectoryID() ||
		next.Generation() != prev.Generation() ||
		next.PageCount() != prev.PageCount() ||
		next.OmittedCount() != prev.OmittedCount() {
		return fmt.Errorf("%w: fetched page %d violates generation invariants", catalog.ErrPageSequence, next.PageIndex())
	}
	return validateAdjacentPages(prev, next)
}

func validateBatchTarget(directory catalog.DirectoryID, batch *FetchBatch) error {
	if batch.directory != directory {
		return fmt.Errorf("%w: fetched batch directory does not match commit target", catalog.ErrPageSequence)
	}
	return validatePageIdentity(directory, batch.target)
}

func validateAdjacentPages(left, right catalog.CatalogPage) error {
	if right.PageIndex() != left.PageIndex()+1 || right.Previous() != left.Commitment() {
		return fmt.Errorf("%w: page %d breaks predecessor hash chain", catalog.ErrPageSequence, right.PageIndex())
	}
	if !pagesInCanonicalOrder(left, right) {
		return fmt.Errorf("%w: pages %d and %d are not in canonical name order", catalog.ErrPageSequence, left.PageIndex(), right.PageIndex())
	}
	return nil
}

// validateSameGenerationCommit enforces immutable metadata, page-0 anchor,
// resident same-index / neighbor linkage, and parked-cursor boundaries whenever
// a commit shares the directory's current generation. Cross-generation commits
// (G1 -> G2) are intentionally left to freshness ordering.
func validateSameGenerationCommit(dir *dirState, batch *FetchBatch) error {
	target := batch.target
	if !dir.hasGeneration || dir.generation != target.Generation() {
		return nil
	}
	if dir.pageCount != target.PageCount() || dir.omittedCount != target.OmittedCount() {
		return fmt.Errorf("%w: same-generation metadata mutated", catalog.ErrPageSequence)
	}
	if batch.hasPage0 && dir.hasPage0Commitment && batch.page0Commitment != dir.page0Commitment {
		return fmt.Errorf("%w: same-generation page 0 equivocated", catalog.ErrPageSequence)
	}
	targetChecked := false
	if err := batch.forEachRetained(func(page catalog.CatalogPage) error {
		if page.PageIndex() == target.PageIndex() {
			targetChecked = true
		}
		return validatePageAgainstResident(dir, page)
	}); err != nil {
		return err
	}
	if !targetChecked {
		return validatePageAgainstResident(dir, target)
	}
	return nil
}

func validateDroppedPageAgainstDir(dir *dirState, page catalog.CatalogPage) error {
	if !dir.hasGeneration || dir.generation != page.Generation() {
		return nil
	}
	if dir.pageCount != page.PageCount() || dir.omittedCount != page.OmittedCount() {
		return fmt.Errorf("%w: same-generation metadata mutated", catalog.ErrPageSequence)
	}
	if page.PageIndex() == 0 && dir.hasPage0Commitment && page.Commitment() != dir.page0Commitment {
		return fmt.Errorf("%w: same-generation page 0 equivocated", catalog.ErrPageSequence)
	}
	return validatePageAgainstResident(dir, page)
}

func validatePageAgainstResident(dir *dirState, page catalog.CatalogPage) error {
	if existing, ok := dir.pages[page.PageIndex()]; ok && existing.page.Commitment() != page.Commitment() {
		return fmt.Errorf("%w: same-generation page %d equivocated", catalog.ErrPageSequence, page.PageIndex())
	}
	if page.PageIndex() > 0 {
		if left, ok := dir.pages[page.PageIndex()-1]; ok {
			if err := validateAdjacentPages(left.page, page); err != nil {
				return err
			}
		}
	}
	if right, ok := dir.pages[page.PageIndex()+1]; ok {
		if err := validateAdjacentPages(page, right.page); err != nil {
			return err
		}
	}
	return validatePageAgainstParkedCursor(dir.cursor, page)
}

func validatePageAgainstParkedCursor(cursor *parkedCursor, page catalog.CatalogPage) error {
	if cursor == nil || cursor.generation != page.Generation() {
		return nil
	}
	if cursor.pageCount != page.PageCount() || cursor.omittedCount != page.OmittedCount() {
		return fmt.Errorf("%w: same-generation commit contradicts parked cursor metadata", catalog.ErrPageSequence)
	}
	if cursor.nextIndex > 0 && page.PageIndex() == cursor.nextIndex-1 && page.Commitment() != cursor.prevCommitment {
		return fmt.Errorf("%w: page %d contradicts parked cursor commitment", catalog.ErrPageSequence, page.PageIndex())
	}
	if page.PageIndex() == cursor.nextIndex && page.Previous() != cursor.prevCommitment {
		return fmt.Errorf("%w: page %d breaks parked cursor chain", catalog.ErrPageSequence, page.PageIndex())
	}
	return nil
}

func pagesInCanonicalOrder(left, right catalog.CatalogPage) bool {
	leftCount := left.EntryCount()
	rightCount := right.EntryCount()
	if leftCount == 0 || rightCount == 0 {
		return true
	}
	leftLast, okLeft := left.Entry(uint32(leftCount - 1))
	rightFirst, okRight := right.Entry(0)
	return okLeft && okRight && leftLast.Name() < rightFirst.Name()
}

func validateCompletePageChain(
	directory catalog.DirectoryID,
	generation catalog.DirectoryGeneration,
	pages []catalog.CatalogPage,
) bool {
	var validator catalog.DirectoryPageChainValidator
	for _, page := range pages {
		if page.DirectoryID() != directory || page.Generation() != generation {
			return false
		}
		if err := validator.AcceptPage(page); err != nil {
			return false
		}
	}
	committed, err := validator.Finish()
	return err == nil &&
		committed.DirectoryID() == directory &&
		committed.Generation() == generation &&
		committed.PageCount() == uint32(len(pages))
}
