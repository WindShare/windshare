package browsecache

import (
	"fmt"

	"github.com/windshare/windshare/core/catalog"
)

type retainedPage struct {
	page  catalog.CatalogPage
	bytes uint64
}

// FetchBatch accumulates one contiguous, chain-validated sequence of fetched
// directory pages while bounding retained decoded pages to a byte budget.
// Dropping early pages preserves O(1) chain validation, the page-0 commitment
// anchor, and the latest target page so CommitFetch stays atomic and enforces
// same-generation invariants without buffering unbounded prefixes in memory.
type FetchBatch struct {
	store     *Store
	directory catalog.DirectoryID
	maxBytes  uint64

	hasPage0        bool
	page0Commitment catalog.PageCommitment
	hasTarget       bool
	target          catalog.CatalogPage

	ring      []retainedPage
	ringHead  int
	ringCount int
	ringBytes uint64
}

// NewFetchBatch creates a standalone bounded fetch batch for directory. A zero
// maxBytes falls back to DefaultMaxBytes.
func NewFetchBatch(directory catalog.DirectoryID, maxBytes uint64) FetchBatch {
	if maxBytes == 0 {
		maxBytes = DefaultMaxBytes
	}
	return FetchBatch{
		directory: directory,
		maxBytes:  maxBytes,
	}
}

// NewBatch creates a FetchBatch bound to this token's directory, cache byte
// budget, and Store consistency checks.
func (t FetchToken) NewBatch() FetchBatch {
	batch := NewFetchBatch(t.directory, t.maxBytes)
	batch.store = t.store
	return batch
}

func (b *FetchBatch) Directory() catalog.DirectoryID { return b.directory }
func (b *FetchBatch) MaxBytes() uint64               { return b.maxBytes }
func (b *FetchBatch) HasTarget() bool                { return b.hasTarget }
func (b *FetchBatch) Target() catalog.CatalogPage    { return b.target }
func (b *FetchBatch) RetainedCount() int             { return b.ringCount }
func (b *FetchBatch) RetainedBytes() uint64          { return b.ringBytes }

// Append validates page against the batch's generation invariants and hash
// chain, then retains it in the bounded sliding tail window. When an older page
// slides out of the window (or a page exceeds maxBytes), same-generation
// consistency against resident Store state is verified before the page is
// discarded so mid-chain equivocation cannot hide behind eviction.
func (b *FetchBatch) Append(page catalog.CatalogPage) error {
	if b.directory.IsZero() {
		return fmt.Errorf("%w: fetch batch lacks directory identity", catalog.ErrPageSequence)
	}
	if err := validatePageIdentity(b.directory, page); err != nil {
		return err
	}
	if b.hasTarget {
		if err := validatePageContinuation(b.target, page); err != nil {
			return err
		}
	}

	limit := b.maxBytes
	if limit == 0 {
		limit = DefaultMaxBytes
	}
	pageBytes := page.EstimatedMemoryBytes()
	if pageBytes == 0 || pageBytes > limit {
		if b.store != nil {
			if err := b.store.verifyDroppedPageConsistency(b.directory, page); err != nil {
				return err
			}
		}
		b.recordMetadata(page)
		return nil
	}

	evictCount := 0
	var freedBytes uint64
	for evictCount < b.ringCount && pageBytes > limit-(b.ringBytes-freedBytes) {
		idx := (b.ringHead + evictCount) % len(b.ring)
		freedBytes += b.ring[idx].bytes
		evictCount++
	}
	if evictCount > 0 && b.store != nil {
		if err := b.store.verifyDroppedRingConsistency(b.directory, b, evictCount); err != nil {
			return err
		}
	}
	for range evictCount {
		b.popOldest()
	}

	b.recordMetadata(page)
	b.pushNewest(page, pageBytes)
	return nil
}

func (b *FetchBatch) recordMetadata(page catalog.CatalogPage) {
	if page.PageIndex() == 0 {
		b.hasPage0 = true
		b.page0Commitment = page.Commitment()
	}
	b.target = page
	b.hasTarget = true
}

func (b *FetchBatch) popOldest() {
	oldest := b.ring[b.ringHead]
	// Zero the slot immediately so evicted entry slices become GC-eligible
	// during long scans rather than staying referenced by the ring array.
	b.ring[b.ringHead] = retainedPage{}
	b.ringHead = (b.ringHead + 1) % len(b.ring)
	b.ringCount--
	b.ringBytes -= oldest.bytes
}

func (b *FetchBatch) pushNewest(page catalog.CatalogPage, pageBytes uint64) {
	if b.ringCount == len(b.ring) {
		b.growRing()
	}
	tail := (b.ringHead + b.ringCount) % len(b.ring)
	b.ring[tail] = retainedPage{page: page, bytes: pageBytes}
	b.ringCount++
	b.ringBytes += pageBytes
}

func (b *FetchBatch) growRing() {
	newCap := len(b.ring) * 2
	if newCap == 0 {
		newCap = 1
	}
	grown := make([]retainedPage, newCap)
	if b.ringCount > 0 {
		firstPart := min(b.ringCount, len(b.ring)-b.ringHead)
		copy(grown, b.ring[b.ringHead:b.ringHead+firstPart])
		if firstPart < b.ringCount {
			copy(grown[firstPart:], b.ring[:b.ringCount-firstPart])
		}
	}
	b.ring = grown
	b.ringHead = 0
}

func (b *FetchBatch) forEachRetained(fn func(catalog.CatalogPage) error) error {
	for i := range b.ringCount {
		idx := (b.ringHead + i) % len(b.ring)
		if err := fn(b.ring[idx].page); err != nil {
			return err
		}
	}
	return nil
}
