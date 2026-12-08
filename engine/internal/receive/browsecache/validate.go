package browsecache

import (
	"fmt"

	"github.com/windshare/windshare/core/catalog"
)

func validateFetchedPages(
	directory catalog.DirectoryID,
	fetched []catalog.CatalogPage,
	target catalog.CatalogPage,
) error {
	if target.ShareInstance().IsZero() || target.DirectoryID() != directory ||
		target.Generation().IsZero() || target.PageCount() == 0 || target.Commitment().IsZero() {
		return fmt.Errorf("%w: target page lacks valid generation identity", catalog.ErrPageSequence)
	}
	for i, page := range fetched {
		if err := validateFetchedPageElement(directory, target, page); err != nil {
			return err
		}
		if i > 0 {
			if err := validateAdjacentPages(fetched[i-1], page); err != nil {
				return err
			}
		}
	}
	last := fetched[len(fetched)-1]
	if last.PageIndex() != target.PageIndex() || last.Commitment() != target.Commitment() {
		return fmt.Errorf("%w: fetched batch does not end at target page", catalog.ErrPageSequence)
	}
	return nil
}

func validateFetchedPageElement(
	directory catalog.DirectoryID,
	target catalog.CatalogPage,
	page catalog.CatalogPage,
) error {
	if page.Commitment().IsZero() ||
		page.ShareInstance() != target.ShareInstance() ||
		page.DirectoryID() != directory ||
		page.Generation() != target.Generation() ||
		page.PageCount() != target.PageCount() ||
		page.OmittedCount() != target.OmittedCount() ||
		page.PageIndex() >= target.PageCount() ||
		(page.PageIndex() == 0) != page.Previous().IsZero() {
		return fmt.Errorf("%w: fetched page %d violates generation invariants", catalog.ErrPageSequence, page.PageIndex())
	}
	return nil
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
func validateSameGenerationCommit(
	dir *dirState,
	fetched []catalog.CatalogPage,
	target catalog.CatalogPage,
) error {
	if !dir.hasGeneration || dir.generation != target.Generation() {
		return nil
	}
	if dir.pageCount != target.PageCount() || dir.omittedCount != target.OmittedCount() {
		return fmt.Errorf("%w: same-generation metadata mutated", catalog.ErrPageSequence)
	}
	if fetched[0].PageIndex() == 0 && dir.hasPage0Commitment && fetched[0].Commitment() != dir.page0Commitment {
		return fmt.Errorf("%w: same-generation page 0 equivocated", catalog.ErrPageSequence)
	}
	if err := validateAgainstCachedPages(dir, fetched); err != nil {
		return err
	}
	return validateAgainstParkedCursor(dir.cursor, fetched, target)
}

func validateAgainstCachedPages(dir *dirState, fetched []catalog.CatalogPage) error {
	for _, page := range fetched {
		if existing, ok := dir.pages[page.PageIndex()]; ok && existing.page.Commitment() != page.Commitment() {
			return fmt.Errorf("%w: same-generation page %d equivocated", catalog.ErrPageSequence, page.PageIndex())
		}
	}
	first := fetched[0]
	if first.PageIndex() > 0 {
		if left, ok := dir.pages[first.PageIndex()-1]; ok {
			if err := validateAdjacentPages(left.page, first); err != nil {
				return err
			}
		}
	}
	last := fetched[len(fetched)-1]
	if right, ok := dir.pages[last.PageIndex()+1]; ok {
		if err := validateAdjacentPages(last, right.page); err != nil {
			return err
		}
	}
	return nil
}

func validateAgainstParkedCursor(
	cursor *parkedCursor,
	fetched []catalog.CatalogPage,
	target catalog.CatalogPage,
) error {
	if cursor == nil || cursor.generation != target.Generation() {
		return nil
	}
	if cursor.pageCount != target.PageCount() || cursor.omittedCount != target.OmittedCount() {
		return fmt.Errorf("%w: same-generation commit contradicts parked cursor metadata", catalog.ErrPageSequence)
	}
	for _, page := range fetched {
		if cursor.nextIndex > 0 && page.PageIndex() == cursor.nextIndex-1 && page.Commitment() != cursor.prevCommitment {
			return fmt.Errorf("%w: page %d contradicts parked cursor commitment", catalog.ErrPageSequence, page.PageIndex())
		}
		if page.PageIndex() == cursor.nextIndex && page.Previous() != cursor.prevCommitment {
			return fmt.Errorf("%w: page %d breaks parked cursor chain", catalog.ErrPageSequence, page.PageIndex())
		}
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
