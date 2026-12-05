package catalogflow

import (
	"errors"
	"fmt"

	"github.com/windshare/windshare/core/catalog"
)

type AcceptStatus uint8

const (
	PageAccepted AcceptStatus = iota + 1
	PageReplay
	GenerationCommitted
)

type Assembler struct {
	shareInstance catalog.ShareInstance
	directoryID   catalog.DirectoryID
	maxPages      uint32
	chain         catalog.DirectoryPageChainValidator
	pages         []catalog.CatalogPage
	snapshot      catalog.DirectorySnapshot
}

func NewAssembler(instance catalog.ShareInstance, directory catalog.DirectoryID, maxPages uint32) (*Assembler, error) {
	if instance.IsZero() || directory.IsZero() || maxPages == 0 {
		return nil, errors.New("catalog assembler requires identities and a positive page budget")
	}
	return &Assembler{shareInstance: instance, directoryID: directory, maxPages: maxPages}, nil
}

func (a *Assembler) Accept(object VerifiedObject) (AcceptStatus, error) {
	if object.Failure != nil {
		return a.acceptFailure(object)
	}
	return a.acceptPage(object.Page)
}

func (a *Assembler) acceptFailure(object VerifiedObject) (AcceptStatus, error) {
	if a.chain.Terminal() {
		return 0, ErrPostTerminal
	}
	if len(a.pages) != 0 {
		return 0, ErrPageConflict
	}
	if !object.Page.ShareInstance().IsZero() {
		return 0, ErrUnverifiedObject
	}
	failure, err := NewDirectoryFailure(*object.Failure)
	if err != nil {
		return 0, err
	}
	if failure.ShareInstance != a.shareInstance || failure.DirectoryID != a.directoryID {
		return 0, ErrObjectIdentity
	}
	return 0, failure
}

func (a *Assembler) acceptPage(page catalog.CatalogPage) (AcceptStatus, error) {
	if page.ShareInstance().IsZero() {
		return 0, ErrUnverifiedObject
	}
	if page.ShareInstance() != a.shareInstance || page.DirectoryID() != a.directoryID {
		return 0, ErrObjectIdentity
	}
	if generation := a.chain.Generation(); !generation.IsZero() && page.Generation() != generation {
		return 0, ErrObjectIdentity
	}

	index := page.PageIndex()
	if a.chain.Generation().IsZero() && index != 0 {
		return 0, ErrPageGap
	}
	if uint64(index) < uint64(len(a.pages)) {
		return a.acceptReplay(index, page)
	}
	return a.acceptNewPage(index, page)
}

func (a *Assembler) acceptReplay(index uint32, page catalog.CatalogPage) (AcceptStatus, error) {
	committed := a.pages[index]
	if committed.Commitment() != page.Commitment() ||
		committed.PageCount() != page.PageCount() ||
		committed.OmittedCount() != page.OmittedCount() {
		return 0, ErrPageConflict
	}
	return PageReplay, nil
}

func (a *Assembler) acceptNewPage(index uint32, page catalog.CatalogPage) (AcceptStatus, error) {
	if a.chain.Terminal() {
		return 0, ErrPostTerminal
	}
	if uint64(index) != uint64(len(a.pages)) {
		return 0, ErrPageGap
	}
	if index >= a.maxPages {
		return 0, ErrClientBudget
	}
	// Validate on an isolated O(1) copy first so a terminal snapshot rejection
	// (e.g. cross-page sibling collision) never leaves the assembler marked terminal.
	nextChain := a.chain
	if err := nextChain.AcceptPage(page); err != nil {
		return 0, mapPageChainError(err)
	}
	if !page.Terminal() {
		a.pages = append(a.pages, page)
		a.chain = nextChain
		return PageAccepted, nil
	}
	candidate := append(append([]catalog.CatalogPage(nil), a.pages...), page)
	snapshot, err := catalog.NewDirectorySnapshot(candidate)
	if err != nil {
		return 0, fmt.Errorf("commit verified catalog generation: %w", err)
	}
	a.pages = candidate
	a.chain = nextChain
	a.snapshot = snapshot
	return GenerationCommitted, nil
}

func (a *Assembler) NextRequest() (ListRequest, error) {
	if a.chain.Terminal() {
		return ListRequest{}, ErrPostTerminal
	}
	index := uint32(len(a.pages))
	if index == 0 {
		return NewListRequest(a.directoryID, nil, 0)
	}
	generation := a.chain.Generation()
	return NewListRequest(a.directoryID, &generation, index)
}

func (a *Assembler) Snapshot() (catalog.DirectorySnapshot, bool) {
	return a.snapshot, a.chain.Terminal()
}

// AcceptedPages reports how many consecutive pages have been accepted so far,
// distinct from CatalogPage.PageCount() which is the generation's total pages.
func (a *Assembler) AcceptedPages() int { return len(a.pages) }
