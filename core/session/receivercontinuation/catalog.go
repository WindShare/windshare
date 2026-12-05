package receivercontinuation

import (
	"context"

	"github.com/windshare/windshare/core/catalog"

	"github.com/windshare/windshare/core/session"
	"github.com/windshare/windshare/core/session/catalogflow"
	receiversession "github.com/windshare/windshare/core/session/receiversession"
)

type cursorOpenPolicy uint8

const (
	// cursorOpenCached serves transfer discovery: consume-once prefetch ->
	// immutable handshake root preload -> live session cursor.
	cursorOpenCached cursorOpenPolicy = iota
	// cursorOpenShapeProbe serves output shape resolution: immutable handshake
	// root preload -> live on-demand cursor that records completed generations
	// for the immediately following TransferJob without consuming prior prefetch.
	cursorOpenShapeProbe
	// cursorOpenLive always queries the live sender (e.g. browse & forceRefresh).
	cursorOpenLive
)

// OpenDirectoryPages opens a directory page cursor configured for mode.
func (s *Session) OpenDirectoryPages(ctx context.Context, id catalog.DirectoryID, mode catalog.PageReadMode) (catalog.DirectoryPageCursor, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if !mode.Valid() {
		return nil, catalogflow.ErrInvalidRequest
	}
	return s.openDirectoryPages(ctx, id, cursorOpenCached, mode)
}

// OpenDirectoryPagesLive bypasses any consume-once transfer prefetch entry and
// handshake preload to open a pull-on-demand forward-only cursor directly on the
// live session.
func (s *Session) OpenDirectoryPagesLive(ctx context.Context, id catalog.DirectoryID) (catalog.DirectoryPageCursor, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return s.openDirectoryPages(ctx, id, cursorOpenLive, catalog.PageReadOnDemand)
}

type continuationShapeCatalog struct {
	session *Session
}

func (c continuationShapeCatalog) OpenDirectoryPages(ctx context.Context, id catalog.DirectoryID) (catalog.DirectoryPageCursor, error) {
	return c.session.openDirectoryPages(ctx, id, cursorOpenShapeProbe, catalog.PageReadOnDemand)
}

func (s *Session) openDirectoryPages(ctx context.Context, id catalog.DirectoryID, policy cursorOpenPolicy, mode catalog.PageReadMode) (catalog.DirectoryPageCursor, error) {
	cursor := &directoryCursor{
		owner:          s,
		directory:      id,
		policy:         policy,
		recordPrefetch: policy == cursorOpenShapeProbe,
		mode:           mode,
	}
	if err := cursor.open(ctx); err != nil {
		return nil, err
	}
	return cursor, nil
}

type directoryCursor struct {
	owner           *Session
	directory       catalog.DirectoryID
	runtime         *receiversession.Runtime
	cursor          catalog.DirectoryPageCursor
	mode            catalog.PageReadMode
	count           uint32
	commitment      catalog.PageCommitment
	closed          bool
	policy          cursorOpenPolicy
	recordPrefetch  bool
	prefetchAborted bool
	prefetchPages   []catalog.CatalogPage
	prefetchBytes   uint64
}

func (c *directoryCursor) open(ctx context.Context) error {
	for {
		c.runtime = c.owner.Runtime()
		dependencies, err := c.runtime.TransferDependencies()
		if err != nil {
			return err
		}
		switch c.policy {
		case cursorOpenLive:
			c.cursor, err = dependencies.OpenDirectoryPagesLive(ctx, c.directory)
		case cursorOpenShapeProbe:
			var fromPreload bool
			c.cursor, fromPreload, err = dependencies.OpenDirectoryPagesForShape(ctx, c.directory)
			if err == nil && fromPreload {
				// Handshake-preloaded synthetic roots remain available to TransferJob
				// directly on the runtime, so skip duplicating them into one-shot prefetch.
				c.recordPrefetch = false
			}
		default:
			c.cursor, err = dependencies.OpenDirectoryPages(ctx, c.directory, c.mode)
		}
		if err == nil {
			return nil
		}
		if !c.runtime.AwaitPathRetirement(ctx) {
			return err
		}
		if err = c.owner.recover(ctx, c.runtime); err != nil {
			return err
		}
	}
}
func (c *directoryCursor) Next(ctx context.Context) (catalog.CatalogPage, bool, error) {
	if c.closed {
		return catalog.CatalogPage{}, false, session.ErrRuntimeClosed
	}
	for {
		page, ok, err := c.cursor.Next(ctx)
		if err == nil {
			c.recordPageResult(page, ok)
			return page, ok, nil
		}
		c.abortPrefetch()
		if !c.runtime.AwaitPathRetirement(ctx) {
			return page, ok, err
		}
		_ = c.cursor.Close()
		if err = c.owner.recover(ctx, c.runtime); err != nil {
			return catalog.CatalogPage{}, false, err
		}
		if err = c.restore(ctx); err != nil {
			return catalog.CatalogPage{}, false, err
		}
	}
}

func (c *directoryCursor) recordPageResult(page catalog.CatalogPage, ok bool) {
	if ok {
		c.count++
		c.commitment = page.Commitment()
		c.bufferPrefetchPage(page)
		return
	}
	if !c.recordPrefetch || c.prefetchAborted {
		return
	}
	if len(c.prefetchPages) > 0 && c.prefetchPages[len(c.prefetchPages)-1].Terminal() {
		c.runtime.RecordPrefetchedDirectory(c.directory, c.prefetchPages)
	}
	c.abortPrefetch()
}

func (c *directoryCursor) bufferPrefetchPage(page catalog.CatalogPage) {
	if !c.recordPrefetch || c.prefetchAborted {
		return
	}
	pageBytes := page.EstimatedMemoryBytes()
	if pageBytes == 0 || pageBytes > receiversession.MaxPrefetchedDirectoryBytes-c.prefetchBytes {
		c.abortPrefetch()
		return
	}
	c.prefetchPages = append(c.prefetchPages, page)
	c.prefetchBytes += pageBytes
}

func (c *directoryCursor) abortPrefetch() {
	c.prefetchAborted = true
	c.prefetchPages = nil
	c.prefetchBytes = 0
}
func (c *directoryCursor) restore(ctx context.Context) error {
	for {
		if err := c.open(ctx); err != nil {
			return err
		}
		err := c.replay(ctx)
		if err == nil || !c.runtime.AwaitPathRetirement(ctx) {
			return err
		}
		_ = c.cursor.Close()
		if err = c.owner.recover(ctx, c.runtime); err != nil {
			return err
		}
	}
}

// The last commitment authenticates the complete prefix, so recovery stores no
// duplicate catalog payload and never merges entries from changed generations.
func (c *directoryCursor) replay(ctx context.Context) error {
	for index := uint32(0); index < c.count; index++ {
		replay, exists, err := c.cursor.Next(ctx)
		if err != nil {
			return err
		}
		if !exists || (index+1 == c.count && replay.Commitment() != c.commitment) {
			return catalog.ErrDirectoryStale
		}
	}
	return nil
}

func (c *directoryCursor) Close() error {
	if c.closed {
		return nil
	}
	c.closed = true
	c.prefetchAborted = true
	c.prefetchPages = nil
	err := c.cursor.Close()
	if c.runtime.PathsExhausted() {
		return nil
	}
	return err
}
