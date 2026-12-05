// Package catalogwalk owns streaming validation of authenticated terminal
// catalog generations. Callers reduce entries into bounded facts and discard
// those provisional facts unless the walk returns a complete generation.
package catalogwalk

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/windshare/windshare/core/catalog"
)

var (
	ErrInvalidTerminalGenerationWalk = errors.New("terminal catalog generation walk is invalid")
	ErrTerminalGenerationIntegrity   = errors.New("terminal catalog generation failed integrity validation")
)

// BudgetLimit identifies the local resource dimension that stopped a walk.
// Exhaustion is proof inability, not catalog corruption.
type BudgetLimit uint8

const (
	BudgetWithinLimits BudgetLimit = iota
	BudgetAuthenticatedPages
	BudgetEntries
	BudgetAuthenticatedMetadata
)

func (limit BudgetLimit) Valid() bool {
	return limit >= BudgetAuthenticatedPages && limit <= BudgetAuthenticatedMetadata
}

// Limits bounds aggregate accepted work across any number of directory walks.
type Limits struct {
	authenticatedPages    uint32
	entries               uint32
	authenticatedMetadata uint64
}

func NewLimits(authenticatedPages, entries uint32, authenticatedMetadata uint64) (Limits, bool) {
	limits := Limits{
		authenticatedPages:    authenticatedPages,
		entries:               entries,
		authenticatedMetadata: authenticatedMetadata,
	}
	return limits, limits.valid()
}

func (limits Limits) valid() bool {
	return limits.authenticatedPages > 0 && limits.entries > 0 && limits.authenticatedMetadata > 0
}

// Usage reports only pages accepted into semantic validation. A page that
// crosses a local bound is released by the cursor without becoming proof input;
// metadata bytes charge its bounded decoded catalog representation.
type Usage struct {
	AuthenticatedPages         uint32
	Entries                    uint32
	AuthenticatedMetadataBytes uint64
}

// Meter applies one aggregate limit across a multi-directory proof.
type Meter struct {
	limits Limits
	usage  Usage
}

func NewMeter(limits Limits) (*Meter, bool) {
	if !limits.valid() {
		return nil, false
	}
	return &Meter{limits: limits}, true
}

func (meter *Meter) Usage() Usage {
	if meter == nil {
		return Usage{}
	}
	return meter.usage
}

func (meter *Meter) consume(page catalog.CatalogPage) BudgetLimit {
	if meter == nil {
		return BudgetAuthenticatedPages
	}
	pageEntries := uint32(page.EntryCount())
	pageMetadata := page.EstimatedMemoryBytes()
	switch {
	case meter.usage.AuthenticatedPages >= meter.limits.authenticatedPages:
		return BudgetAuthenticatedPages
	case pageEntries > meter.limits.entries-meter.usage.Entries:
		return BudgetEntries
	case pageMetadata > meter.limits.authenticatedMetadata-meter.usage.AuthenticatedMetadataBytes:
		return BudgetAuthenticatedMetadata
	default:
		meter.usage.AuthenticatedPages++
		meter.usage.Entries += pageEntries
		meter.usage.AuthenticatedMetadataBytes += pageMetadata
		return BudgetWithinLimits
	}
}

// PageRetentionState describes the cumulative generation footprint offered to
// a WalkRequest.RetainPages predicate before buffering a validated page.
type PageRetentionState struct {
	Pages    uint32
	Bytes    uint64
	Terminal bool
}

// WalkRequest configures one forward-only authenticated generation walk.
// RetainPages is optional: leaving it nil disables in-memory page buffering.
// When provided, returning false immediately releases any buffered pages and
// continues streaming validation in O(1) page memory without failing the walk.
type WalkRequest struct {
	Cursor            catalog.DirectoryPageCursor
	ExpectedShare     catalog.ShareInstance
	ExpectedDirectory catalog.DirectoryID
	Meter             *Meter
	RetainPages       func(PageRetentionState) bool
	Visit             func(catalog.Entry) error
}

// TerminalGeneration is usable proof only when Validated is true. Source
// exclusions do not invalidate the authenticated catalog or its terminal page.
type TerminalGeneration struct {
	Directory   catalog.CommittedDirectory
	commitments *terminalGenerationCommitments
	pages       *terminalGenerationPages
	Validated   bool
	Exhausted   BudgetLimit
}

type terminalGenerationCommitments struct {
	values []catalog.PageCommitment
}

type terminalGenerationPages struct {
	values []catalog.CatalogPage
	bytes  uint64
}

// PageCommitments returns the authenticated chain needed to replay the same
// generation without exposing mutable walker state.
func (generation TerminalGeneration) PageCommitments() []catalog.PageCommitment {
	if generation.commitments == nil {
		return nil
	}
	return append([]catalog.PageCommitment(nil), generation.commitments.values...)
}

// RetainedPages returns the already-authenticated pages when the caller's
// retention predicate accepted the entire terminal generation, allowing callers
// to replay entries in memory without reopening a network cursor.
func (generation TerminalGeneration) RetainedPages() ([]catalog.CatalogPage, bool) {
	if !generation.Validated || generation.pages == nil || len(generation.pages.values) == 0 {
		return nil, false
	}
	return append([]catalog.CatalogPage(nil), generation.pages.values...), true
}

// RetainedPageBytes reports the total estimated metadata bytes of RetainedPages.
func (generation TerminalGeneration) RetainedPageBytes() uint64 {
	if !generation.Validated || generation.pages == nil {
		return 0
	}
	return generation.pages.bytes
}

// ReadTerminalGeneration validates one forward-only generation against its
// expected authenticated scope. request.Visit must only update disposable,
// bounded reducer state: entries remain provisional until this function returns
// a complete generation. Optional page retention via request.RetainPages is
// orthogonal to request.Meter.
func ReadTerminalGeneration(
	ctx context.Context,
	request WalkRequest,
) (result TerminalGeneration, resultErr error) {
	if ctx == nil || request.Cursor == nil || request.ExpectedShare.IsZero() ||
		request.ExpectedDirectory.IsZero() || request.Meter == nil || request.Visit == nil {
		return TerminalGeneration{}, ErrInvalidTerminalGenerationWalk
	}
	defer func() {
		resultErr = terminalCursorCloseError(resultErr, request.Cursor.Close())
	}()

	var validator catalog.DirectoryGenerationValidator
	commitments := make([]catalog.PageCommitment, 0, 1)
	retained := newRetainedPageBuffer(request.RetainPages)
	for {
		page, ok, err := request.Cursor.Next(ctx)
		if err != nil {
			return TerminalGeneration{}, err
		}
		if !ok {
			return finishTerminalGeneration(
				&validator, request.ExpectedShare, request.ExpectedDirectory, commitments, &retained,
			)
		}
		if err := acceptTerminalPage(
			&validator, page, request.ExpectedShare, request.ExpectedDirectory,
		); err != nil {
			return TerminalGeneration{}, err
		}
		if limit := request.Meter.consume(page); limit != BudgetWithinLimits {
			return TerminalGeneration{Exhausted: limit}, nil
		}
		retained.record(page)
		commitments = append(commitments, page.Commitment())
		if err := visitTerminalPageEntries(ctx, page, request.Visit); err != nil {
			return TerminalGeneration{}, err
		}
	}
}

type retainedPageBuffer struct {
	retain  func(PageRetentionState) bool
	bytes   uint64
	pages   []catalog.CatalogPage
	dropped bool
}

func newRetainedPageBuffer(retain func(PageRetentionState) bool) retainedPageBuffer {
	return retainedPageBuffer{
		retain:  retain,
		dropped: retain == nil,
	}
}

func (buffer *retainedPageBuffer) record(page catalog.CatalogPage) {
	if buffer.dropped {
		return
	}
	pageBytes := page.EstimatedMemoryBytes()
	if pageBytes == 0 || pageBytes > ^uint64(0)-buffer.bytes {
		buffer.drop()
		return
	}
	nextBytes := buffer.bytes + pageBytes
	state := PageRetentionState{
		Pages:    uint32(len(buffer.pages) + 1),
		Bytes:    nextBytes,
		Terminal: page.Terminal(),
	}
	if !buffer.retain(state) {
		buffer.drop()
		return
	}
	buffer.pages = append(buffer.pages, page)
	buffer.bytes = nextBytes
}

func (buffer *retainedPageBuffer) drop() {
	buffer.dropped = true
	buffer.pages = nil
	buffer.bytes = 0
}

func (buffer *retainedPageBuffer) finish(pageCount int) *terminalGenerationPages {
	if buffer.dropped || len(buffer.pages) == 0 || len(buffer.pages) != pageCount {
		return nil
	}
	// Transfer ownership from the walk-local buffer without an extra slice copy;
	// RetainedPages still returns a defensive clone to callers.
	pages := slices.Clip(buffer.pages)
	bytes := buffer.bytes
	buffer.pages = nil
	buffer.bytes = 0
	return &terminalGenerationPages{
		values: pages,
		bytes:  bytes,
	}
}

func terminalCursorCloseError(resultErr, closeErr error) error {
	if resultErr == nil {
		return closeErr
	}
	if closeErr != nil {
		return errors.Join(resultErr, closeErr)
	}
	return resultErr
}

func finishTerminalGeneration(
	validator *catalog.DirectoryGenerationValidator,
	expectedShare catalog.ShareInstance,
	expectedDirectory catalog.DirectoryID,
	commitments []catalog.PageCommitment,
	retained *retainedPageBuffer,
) (TerminalGeneration, error) {
	committed, err := validator.Finish()
	if err != nil {
		return TerminalGeneration{}, errors.Join(ErrTerminalGenerationIntegrity, err)
	}
	if committed.ShareInstance() != expectedShare || committed.DirectoryID() != expectedDirectory {
		return TerminalGeneration{}, ErrTerminalGenerationIntegrity
	}
	return TerminalGeneration{
		Directory: committed,
		commitments: &terminalGenerationCommitments{
			values: slices.Clip(commitments),
		},
		pages:     retained.finish(len(commitments)),
		Validated: true,
	}, nil
}

func acceptTerminalPage(
	validator *catalog.DirectoryGenerationValidator,
	page catalog.CatalogPage,
	expectedShare catalog.ShareInstance,
	expectedDirectory catalog.DirectoryID,
) error {
	if page.ShareInstance() != expectedShare || page.DirectoryID() != expectedDirectory {
		return fmt.Errorf(
			"%w: page scope differs from the requested directory",
			ErrTerminalGenerationIntegrity,
		)
	}
	if err := validator.AcceptPage(page); err != nil {
		return errors.Join(ErrTerminalGenerationIntegrity, err)
	}
	return nil
}

func visitTerminalPageEntries(
	ctx context.Context,
	page catalog.CatalogPage,
	visit func(catalog.Entry) error,
) error {
	for entryIndex := 0; entryIndex < page.EntryCount(); entryIndex++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		entry, exists := page.Entry(uint32(entryIndex))
		if !exists {
			return ErrTerminalGenerationIntegrity
		}
		if err := visit(entry); err != nil {
			return err
		}
	}
	return nil
}
