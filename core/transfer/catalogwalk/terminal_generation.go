// Package catalogwalk owns streaming validation of authenticated terminal
// catalog generations. Callers reduce entries into bounded facts and discard
// those provisional facts unless the walk returns a complete generation.
package catalogwalk

import (
	"context"
	"errors"
	"fmt"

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

// PageRetention controls optional in-memory page buffering during
// ReadTerminalGeneration. Retention is orthogonal to Meter: exceeding a
// retention limit releases buffered pages and continues streaming validation
// without failing the walk.
type PageRetention struct {
	retainSinglePage bool
	multiPageBytes   uint64
}

// NoPageRetention disables in-memory page buffering for callers that consume
// entries solely through the ReadTerminalGeneration visitor callback.
func NoPageRetention() PageRetention {
	return PageRetention{}
}

// RetainSinglePage buffers single-page terminal generations without retaining
// multi-page generations.
func RetainSinglePage() PageRetention {
	return PageRetention{retainSinglePage: true}
}

// RetainSingleOrMultiPageWithin buffers every single-page terminal generation
// and buffers multi-page generations whose estimated metadata bytes fit within
// maxMultiPageBytes.
func RetainSingleOrMultiPageWithin(maxMultiPageBytes uint64) PageRetention {
	return PageRetention{
		retainSinglePage: true,
		multiPageBytes:   maxMultiPageBytes,
	}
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

// RetainedPages returns the already-authenticated pages when the entire
// terminal generation fit within the caller's replay retention budget, allowing
// callers to replay entries in memory without reopening a network cursor.
func (generation TerminalGeneration) RetainedPages() ([]catalog.CatalogPage, bool) {
	if !generation.Validated || generation.pages == nil || len(generation.pages.values) == 0 {
		return nil, false
	}
	return append([]catalog.CatalogPage(nil), generation.pages.values...), true
}

// RetainedPageBytes reports the estimated metadata bytes retained by
// RetainedPages so callers can account for shared active-stack budgets.
func (generation TerminalGeneration) RetainedPageBytes() uint64 {
	if !generation.Validated || generation.pages == nil {
		return 0
	}
	return generation.pages.bytes
}

// ReadTerminalGeneration validates one forward-only generation against its
// expected authenticated scope. visit must only update disposable, bounded
// reducer state: entries remain provisional until this function returns a
// complete generation. retention configures optional in-memory page buffering
// for subsequent replay and is orthogonal to meter.
func ReadTerminalGeneration(
	ctx context.Context,
	cursor catalog.DirectoryPageCursor,
	expectedShare catalog.ShareInstance,
	expectedDirectory catalog.DirectoryID,
	meter *Meter,
	retention PageRetention,
	visit func(catalog.Entry) error,
) (result TerminalGeneration, resultErr error) {
	if ctx == nil || cursor == nil || expectedShare.IsZero() || expectedDirectory.IsZero() ||
		meter == nil || visit == nil {
		return TerminalGeneration{}, ErrInvalidTerminalGenerationWalk
	}
	defer func() {
		resultErr = terminalCursorCloseError(resultErr, cursor.Close())
	}()

	var validator catalog.DirectoryGenerationValidator
	commitments := make([]catalog.PageCommitment, 0, 1)
	retained := newRetainedPageBuffer(retention)
	for {
		page, ok, err := cursor.Next(ctx)
		if err != nil {
			return TerminalGeneration{}, err
		}
		if !ok {
			return finishTerminalGeneration(
				&validator, expectedShare, expectedDirectory, commitments, &retained,
			)
		}
		if err := acceptTerminalPage(&validator, page, expectedShare, expectedDirectory); err != nil {
			return TerminalGeneration{}, err
		}
		if limit := meter.consume(page); limit != BudgetWithinLimits {
			return TerminalGeneration{Exhausted: limit}, nil
		}
		retained.record(page)
		commitments = append(commitments, page.Commitment())
		if err := visitTerminalPageEntries(ctx, page, visit); err != nil {
			return TerminalGeneration{}, err
		}
	}
}

type retainedPageBuffer struct {
	policy   PageRetention
	bytes    uint64
	pages    []catalog.CatalogPage
	exceeded bool
}

func newRetainedPageBuffer(policy PageRetention) retainedPageBuffer {
	return retainedPageBuffer{
		policy:   policy,
		exceeded: !policy.retainSinglePage && policy.multiPageBytes == 0,
	}
}

func (buffer *retainedPageBuffer) record(page catalog.CatalogPage) {
	if buffer.exceeded {
		return
	}
	pageBytes := page.EstimatedMemoryBytes()
	if pageBytes == 0 {
		buffer.drop()
		return
	}
	if len(buffer.pages) == 0 {
		// Hold page 0 provisionally so single-page generations can always reuse it;
		// if a second page arrives, multiPageBytes decides whether to keep
		// buffering or drop immediately to O(1) streaming memory.
		buffer.pages = append(buffer.pages, page)
		buffer.bytes = pageBytes
		return
	}
	if buffer.bytes > buffer.policy.multiPageBytes ||
		pageBytes > buffer.policy.multiPageBytes-buffer.bytes {
		buffer.drop()
		return
	}
	buffer.pages = append(buffer.pages, page)
	buffer.bytes += pageBytes
}

func (buffer *retainedPageBuffer) drop() {
	buffer.exceeded = true
	buffer.pages = nil
	buffer.bytes = 0
}

func (buffer *retainedPageBuffer) finish(pageCount int) *terminalGenerationPages {
	if buffer.exceeded || len(buffer.pages) == 0 || len(buffer.pages) != pageCount {
		return nil
	}
	return &terminalGenerationPages{
		values: append([]catalog.CatalogPage(nil), buffer.pages...),
		bytes:  buffer.bytes,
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
			values: append([]catalog.PageCommitment(nil), commitments...),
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
