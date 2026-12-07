package receive

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/content"
	"github.com/windshare/windshare/core/transfer"
	transferfault "github.com/windshare/windshare/core/transfer/fault"
)

type fakePreviewReader struct {
	openFn  func(ctx context.Context, attempt int, file catalog.FileID) (transfer.OpenedRevision, error)
	readFn  func(ctx context.Context, attempt int, lease transfer.RevisionHandle, desc content.FileRevisionDescriptor, req content.Range, sink transfer.RangeSink) error
	opens   int
	reads   int
	release []transfer.RevisionHandle
}

func (f *fakePreviewReader) OpenRevision(ctx context.Context, file catalog.FileID) (transfer.OpenedRevision, error) {
	f.opens++
	return f.openFn(ctx, f.opens, file)
}

func (f *fakePreviewReader) ReadRange(
	ctx context.Context,
	lease transfer.RevisionHandle,
	descriptor content.FileRevisionDescriptor,
	requested content.Range,
	sink transfer.RangeSink,
) error {
	f.reads++
	return f.readFn(ctx, f.reads, lease, descriptor, requested, sink)
}

func (f *fakePreviewReader) ReleaseRevision(_ context.Context, lease transfer.RevisionHandle) error {
	f.release = append(f.release, lease)
	return nil
}

func previewHandle(attempt int) transfer.RevisionHandle {
	var handle transfer.RevisionHandle
	handle[0] = byte(attempt)
	return handle
}

func previewDescriptor(
	t *testing.T,
	shareSeed, fileSeed, revSeed byte,
	size uint64,
	modSec int64,
	metaSeed byte,
) content.FileRevisionDescriptor {
	t.Helper()
	var share catalog.ShareInstance
	var file catalog.FileID
	var rev content.FileRevision
	share[0] = shareSeed
	file[0] = fileSeed
	rev[0] = revSeed
	geom, err := content.NewFileGeometry(size, catalog.DefaultChunkSize)
	if err != nil {
		t.Fatalf("NewFileGeometry: %v", err)
	}
	var modified catalog.ModifiedTime
	if modSec > 0 {
		modified, err = catalog.NewModifiedTime(modSec, 0, catalog.TimePrecisionSeconds)
		if err != nil {
			t.Fatalf("NewModifiedTime: %v", err)
		}
	}
	desc, err := content.NewFileRevisionDescriptor(share, file, rev, geom, modified)
	if err != nil {
		t.Fatalf("NewFileRevisionDescriptor: %v", err)
	}
	if metaSeed != 0 {
		var meta content.SourceMetadata
		meta[0] = metaSeed
		desc = content.BindRevisionMetadata(desc, meta)
	}
	return desc
}

func TestClassifyPreviewErrorDistinguishesSourceDriftFromRetryableReopen(t *testing.T) {
	changedFault, err := transferfault.NewSource(transferfault.ScopeFileLocal, transferfault.SourceRevisionChanged)
	if err != nil {
		t.Fatal(err)
	}
	invalidatedFault, err := transferfault.NewSource(transferfault.ScopeFileLocal, transferfault.SourceRevisionInvalidated)
	if err != nil {
		t.Fatal(err)
	}
	unavailableFault, err := transferfault.NewSource(transferfault.ScopeFileLocal, transferfault.SourceUnavailable)
	if err != nil {
		t.Fatal(err)
	}
	prev := previewDescriptor(t, 1, 2, 10, 128, 100, 0xaa)
	reopenedSame := previewDescriptor(t, 1, 2, 11, 128, 100, 0xaa)
	reopenedChanged := previewDescriptor(t, 1, 2, 12, 256, 200, 0xbb)
	prevNoMeta := previewDescriptor(t, 1, 2, 13, 128, 0, 0)
	reopenedNoMeta := previewDescriptor(t, 1, 2, 14, 128, 0, 0)

	cases := []struct {
		name        string
		err         error
		wantChanged bool
	}{
		{
			name:        "source revision changed boundary fault",
			err:         transferfault.Wrap(changedFault, errors.New("stale")),
			wantChanged: true,
		},
		{
			name:        "source revision invalidated boundary fault",
			err:         transferfault.Wrap(invalidatedFault, errors.New("drift")),
			wantChanged: true,
		},
		{
			name:        "direct ErrRevisionStale",
			err:         content.ErrRevisionStale,
			wantChanged: true,
		},
		{
			name:        "direct ErrSourceDrift",
			err:         content.ErrSourceDrift,
			wantChanged: true,
		},
		{
			name:        "direct ErrRevisionDrift",
			err:         content.ErrRevisionDrift,
			wantChanged: true,
		},
		{
			name:        "direct ErrBlockInvalidated",
			err:         transfer.ErrBlockInvalidated,
			wantChanged: true,
		},
		{
			name:        "direct ErrSourceBusy stays retryable",
			err:         content.ErrSourceBusy,
			wantChanged: false,
		},
		{
			name:        "direct ErrRevisionNotFound stays non-drift",
			err:         content.ErrRevisionNotFound,
			wantChanged: false,
		},
		{
			name:        "reopened with metadata mismatch",
			err:         content.NewRevisionReopenedError(prev, reopenedChanged),
			wantChanged: true,
		},
		{
			name:        "reopened with metadata agreement stays retryable",
			err:         content.NewRevisionReopenedError(prev, reopenedSame),
			wantChanged: false,
		},
		{
			name:        "reopened with unavailable metadata never promotes to drift",
			err:         content.NewRevisionReopenedError(prevNoMeta, reopenedNoMeta),
			wantChanged: false,
		},
		{
			name:        "transient source unavailable stays retryable",
			err:         transferfault.Wrap(unavailableFault, errors.New("busy")),
			wantChanged: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := classifyPreviewError(tc.err)
			if isChanged := errors.Is(got, ErrPreviewRevisionChanged); isChanged != tc.wantChanged {
				t.Fatalf("classifyPreviewError(%v) ErrPreviewRevisionChanged = %v, want %v (got=%v)", tc.err, isChanged, tc.wantChanged, got)
			}
		})
	}
}

func TestStreamFilePreviewHandlesSourceDriftAndReusableReopen(t *testing.T) {
	payload := []byte("hello windshare preview\n")
	size := uint64(len(payload))
	prevDesc := previewDescriptor(t, 1, 2, 20, size, 100, 0xcc)
	sameDesc := previewDescriptor(t, 1, 2, 21, size, 100, 0xcc)
	changedDesc := previewDescriptor(t, 1, 2, 22, size+10, 200, 0xdd)
	noMetaPrev := previewDescriptor(t, 1, 2, 23, size, 0, 0)
	noMetaNext := previewDescriptor(t, 1, 2, 24, size, 0, 0)

	t.Run("retries once transparently on metadata-agreement reopen before headers", func(t *testing.T) {
		reader := &fakePreviewReader{
			openFn: func(_ context.Context, attempt int, _ catalog.FileID) (transfer.OpenedRevision, error) {
				desc := prevDesc
				if attempt == 2 {
					desc = sameDesc
				}
				return transfer.OpenedRevision{
					Handle:     previewHandle(attempt),
					Descriptor: desc,
				}, nil
			},
			readFn: func(ctx context.Context, attempt int, _ transfer.RevisionHandle, _ content.FileRevisionDescriptor, req content.Range, sink transfer.RangeSink) error {
				if attempt == 1 {
					return content.NewRevisionReopenedError(prevDesc, sameDesc)
				}
				return sink.WriteRange(ctx, req.Offset, payload[req.Offset:req.End])
			},
		}
		var out bytes.Buffer
		err := streamFilePreview(context.Background(), context.Background(), reader, nil, FilePreviewRequest{
			FileID:       prevDesc.FileID(),
			ExpectedSize: &size,
			Mode:         FilePreviewManual,
			AllowText:    true,
		}, func(FilePreviewMeta) (io.Writer, error) {
			return &out, nil
		})
		if err != nil {
			t.Fatalf("streamFilePreview failed: %v", err)
		}
		if !bytes.Equal(out.Bytes(), payload) {
			t.Fatalf("got payload %q, want %q", out.Bytes(), payload)
		}
		if reader.opens != 2 || len(reader.release) != 2 {
			t.Fatalf("expected 2 opens and 2 releases, got opens=%d releases=%v", reader.opens, reader.release)
		}
	})

	t.Run("repeated metadata-agreement reopen stops bounded without reporting source drift", func(t *testing.T) {
		reader := &fakePreviewReader{
			openFn: func(_ context.Context, attempt int, _ catalog.FileID) (transfer.OpenedRevision, error) {
				return transfer.OpenedRevision{
					Handle:     previewHandle(attempt),
					Descriptor: prevDesc,
				}, nil
			},
			readFn: func(_ context.Context, _ int, _ transfer.RevisionHandle, _ content.FileRevisionDescriptor, _ content.Range, _ transfer.RangeSink) error {
				return content.NewRevisionReopenedError(prevDesc, sameDesc)
			},
		}
		err := streamFilePreview(context.Background(), context.Background(), reader, nil, FilePreviewRequest{
			FileID:       prevDesc.FileID(),
			ExpectedSize: &size,
			Mode:         FilePreviewManual,
			AllowText:    true,
		}, func(FilePreviewMeta) (io.Writer, error) {
			t.Fatal("onReady must not be called on failed header read")
			return nil, nil
		})
		if err == nil {
			t.Fatal("expected error")
		}
		if errors.Is(err, ErrPreviewRevisionChanged) {
			t.Fatalf("unchanged-file reopen must not be classified as ErrPreviewRevisionChanged: %v", err)
		}
		if !errors.Is(err, content.ErrRevisionReopened) {
			t.Fatalf("expected ErrRevisionReopened, got %v", err)
		}
		if reader.opens != 2 || len(reader.release) != 2 {
			t.Fatalf("expected bounded 2 attempts and 2 releases, got opens=%d releases=%v", reader.opens, reader.release)
		}
	})

	t.Run("mismatch reopen fails immediately with ErrPreviewRevisionChanged", func(t *testing.T) {
		reader := &fakePreviewReader{
			openFn: func(_ context.Context, attempt int, _ catalog.FileID) (transfer.OpenedRevision, error) {
				return transfer.OpenedRevision{
					Handle:     previewHandle(attempt),
					Descriptor: prevDesc,
				}, nil
			},
			readFn: func(_ context.Context, _ int, _ transfer.RevisionHandle, _ content.FileRevisionDescriptor, _ content.Range, _ transfer.RangeSink) error {
				return content.NewRevisionReopenedError(prevDesc, changedDesc)
			},
		}
		err := streamFilePreview(context.Background(), context.Background(), reader, nil, FilePreviewRequest{
			FileID:       prevDesc.FileID(),
			ExpectedSize: &size,
			Mode:         FilePreviewManual,
			AllowText:    true,
		}, func(FilePreviewMeta) (io.Writer, error) {
			return io.Discard, nil
		})
		if !errors.Is(err, ErrPreviewRevisionChanged) {
			t.Fatalf("expected ErrPreviewRevisionChanged, got %v", err)
		}
		if reader.opens != 1 || len(reader.release) != 1 {
			t.Fatalf("mismatch reopen must not retry: opens=%d releases=%v", reader.opens, reader.release)
		}
	})

	t.Run("unavailable reopen metadata does not retry or report source drift", func(t *testing.T) {
		reader := &fakePreviewReader{
			openFn: func(_ context.Context, attempt int, _ catalog.FileID) (transfer.OpenedRevision, error) {
				return transfer.OpenedRevision{
					Handle:     previewHandle(attempt),
					Descriptor: noMetaPrev,
				}, nil
			},
			readFn: func(_ context.Context, _ int, _ transfer.RevisionHandle, _ content.FileRevisionDescriptor, _ content.Range, _ transfer.RangeSink) error {
				return content.NewRevisionReopenedError(noMetaPrev, noMetaNext)
			},
		}
		err := streamFilePreview(context.Background(), context.Background(), reader, nil, FilePreviewRequest{
			FileID:       noMetaPrev.FileID(),
			ExpectedSize: &size,
			Mode:         FilePreviewManual,
			AllowText:    true,
		}, func(FilePreviewMeta) (io.Writer, error) {
			return io.Discard, nil
		})
		if err == nil || errors.Is(err, ErrPreviewRevisionChanged) || !errors.Is(err, content.ErrRevisionReopened) {
			t.Fatalf("expected retryable ErrRevisionReopened without ErrPreviewRevisionChanged, got %v", err)
		}
		if reader.opens != 1 || len(reader.release) != 1 {
			t.Fatalf("unavailable reopen must not auto-retry: opens=%d releases=%v", reader.opens, reader.release)
		}
	})

	t.Run("OpenRevision source-changed fault maps to ErrPreviewRevisionChanged", func(t *testing.T) {
		driftFault, err := transferfault.NewSource(transferfault.ScopeFileLocal, transferfault.SourceRevisionChanged)
		if err != nil {
			t.Fatal(err)
		}
		reader := &fakePreviewReader{
			openFn: func(_ context.Context, _ int, _ catalog.FileID) (transfer.OpenedRevision, error) {
				return transfer.OpenedRevision{}, transferfault.Wrap(driftFault, content.ErrRevisionStale)
			},
		}
		err = streamFilePreview(context.Background(), context.Background(), reader, nil, FilePreviewRequest{
			FileID:       prevDesc.FileID(),
			ExpectedSize: &size,
			Mode:         FilePreviewManual,
			AllowText:    true,
		}, func(FilePreviewMeta) (io.Writer, error) {
			return io.Discard, nil
		})
		if !errors.Is(err, ErrPreviewRevisionChanged) {
			t.Fatalf("expected ErrPreviewRevisionChanged, got %v", err)
		}
		if reader.opens != 1 {
			t.Fatalf("expected single open attempt, got %d", reader.opens)
		}
	})
}
