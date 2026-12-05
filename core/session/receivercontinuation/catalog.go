package receivercontinuation

import (
	"context"

	"github.com/windshare/windshare/core/catalog"

	"github.com/windshare/windshare/core/session"
	"github.com/windshare/windshare/core/session/catalogflow"
	receiversession "github.com/windshare/windshare/core/session/receiversession"
)

// OpenDirectoryPages opens a strictly pull-on-demand directory page cursor.
func (s *Session) OpenDirectoryPages(ctx context.Context, id catalog.DirectoryID) (catalog.DirectoryPageCursor, error) {
	return s.openDirectoryPages(ctx, id, false, catalogflow.PagePipeliningDisabled())
}

// OpenDirectoryPagesThrough bounds page pipelining to pages 0..lastPageIndex
// inclusive so UI browsing accelerates multi-page navigation without speculative
// fetches beyond the requested page.
func (s *Session) OpenDirectoryPagesThrough(ctx context.Context, id catalog.DirectoryID, lastPageIndex uint32) (catalog.DirectoryPageCursor, error) {
	return s.openDirectoryPages(ctx, id, false, catalogflow.PagePipeliningThrough(lastPageIndex))
}

type continuationScanCatalog struct {
	session *Session
}

func (c continuationScanCatalog) OpenDirectoryPages(ctx context.Context, id catalog.DirectoryID) (catalog.DirectoryPageCursor, error) {
	return c.session.openDirectoryPages(ctx, id, false, catalogflow.PagePipeliningFull())
}

type continuationShapeCatalog struct {
	session *Session
}

func (c continuationShapeCatalog) OpenDirectoryPages(ctx context.Context, id catalog.DirectoryID) (catalog.DirectoryPageCursor, error) {
	return c.session.openDirectoryPages(ctx, id, true, catalogflow.PagePipeliningDisabled())
}

func (s *Session) openDirectoryPages(ctx context.Context, id catalog.DirectoryID, recordPrefetch bool, pipelining catalogflow.PagePipelining) (catalog.DirectoryPageCursor, error) {
	cursor := &directoryCursor{
		owner:          s,
		directory:      id,
		live:           recordPrefetch,
		recordPrefetch: recordPrefetch,
		pipelining:     pipelining,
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
	pipelining      catalogflow.PagePipelining
	count           uint32
	commitment      catalog.PageCommitment
	closed          bool
	live            bool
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
		if c.live {
			c.cursor, err = dependencies.OpenDirectoryPagesLive(ctx, c.directory)
		} else {
			c.cursor, err = dependencies.OpenDirectoryPagesWithPipeline(ctx, c.directory, c.pipelining)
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
