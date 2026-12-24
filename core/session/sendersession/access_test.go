package sendersession

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/core/content"
	"github.com/windshare/windshare/core/session/catalogflow"
	"github.com/windshare/windshare/core/session/contentflow"
	"github.com/windshare/windshare/core/session/protocolsession"
	"github.com/windshare/windshare/core/transfer"
)

type accessCounts struct {
	started, ended, preloads atomic.Int32
}

func (c *accessCounts) BeginRequest() bool { c.started.Add(1); return true }
func (c *accessCounts) EndRequest()        { c.ended.Add(1) }
func (c *accessCounts) EndRootPreload(delivered bool) {
	c.ended.Add(1)
	if delivered {
		c.preloads.Add(1)
	}
}

func TestSenderAccessFollowsReadsAcrossCatalogAndContent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newVerticalFixture(t)
		counts := &accessCounts{}
		f.senderFactory.accessActivity = counts
		sender, receiver := connectVerticalPair(t, f.senderFactory, f.receiverFactory)
		defer sender.Close()
		defer receiver.Close()
		check := func(started, ended int32) {
			t.Helper()
			synctest.Wait()
			if counts.started.Load() != started || counts.ended.Load() != ended || counts.preloads.Load() != 0 {
				t.Fatalf("access starts/ends/preloads = %d/%d/%d, want %d/%d/0",
					counts.started.Load(), counts.ended.Load(), counts.preloads.Load(), started, ended)
			}
		}
		check(0, 0)
		ctx := t.Context()
		loaded := make(chan error, 1)
		go func() {
			_, err := receiver.Catalog().LoadDirectory(ctx, f.directoryID)
			loaded <- err
		}()
		<-f.scanStarted
		check(1, 0)
		close(f.scanGate)
		if err := <-loaded; err != nil {
			t.Fatal(err)
		}
		check(1, 1)
		opened, err := receiver.OpenRevision(ctx, f.fileID)
		if err != nil {
			t.Fatal(err)
		}
		check(2, 2)
		time.Sleep(contentflow.RevisionLeaseRenewAfter)
		check(2, 2)
		if f.contentStore.renewCalls.Load() == 0 {
			t.Fatal("test did not exercise a lease renewal")
		}
		if err := receiver.BlockBroker().ReadRange(ctx, opened.LeaseID, opened.Descriptor,
			content.Range{End: 1},
			transfer.RangeSinkFunc(func(context.Context, uint64, content.Plaintext) error { return nil }),
		); err != nil {
			t.Fatal(err)
		}
		check(3, 3)
		if err := receiver.ReleaseRevision(ctx, opened.LeaseID); err != nil {
			t.Fatal(err)
		}
		check(3, 3)
	})
}

func TestCatalogAccessExcludesInvalidAndWithdrawnRequests(t *testing.T) {
	f := newVerticalFixture(t)
	request, err := catalogflow.NewListRequest(f.directoryID, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	body, err := catalogflow.EncodeListRequest(request)
	if err != nil {
		t.Fatal(err)
	}
	counts := &accessCounts{}
	handler := newCatalogHandler(nil, nil, counts)
	state := newStubOperationState()
	op := state.admit(1, protocolsession.MessageListChildren)
	if err := handler.serve(t.Context(), op, nil); err == nil {
		t.Fatal("invalid catalog request accepted")
	}
	state.cancel(op.ID())
	if err := handler.serve(t.Context(), op, body); err == nil {
		t.Fatal("withdrawn catalog request executed")
	}
	if counts.started.Load() != 0 {
		t.Fatal("non-executable request counted as access")
	}
}
