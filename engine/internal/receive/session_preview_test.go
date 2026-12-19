package receive

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"testing"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/content"
	"github.com/windshare/windshare/core/session/protocolsession"
	"github.com/windshare/windshare/core/transfer"
	transferfault "github.com/windshare/windshare/core/transfer/fault"
	"github.com/windshare/windshare/core/transfer/revisionwait"
	"github.com/windshare/windshare/engine/internal/preview"
)

type fakePreviewReader struct {
	openFn  func(ctx context.Context, attempt int, file catalog.FileID) (transfer.OpenedRevision, error)
	readFn  func(ctx context.Context, attempt int, lease transfer.RevisionHandle, desc content.FileRevisionDescriptor, req content.Range, sink transfer.RangeSink) error
	opens   int
	reads   int
	release []transfer.RevisionHandle
}

func (f *fakePreviewReader) ProtocolSessionID() protocolsession.ProtocolSessionID {
	return protocolsession.ProtocolSessionID{1}
}

func (f *fakePreviewReader) PrioritizeRevisionRetry(context.Context, *revisionwait.CapacitySignal) *revisionwait.RetryTurn {
	return nil
}

func (f *fakePreviewReader) WaitSessionChange(ctx context.Context, _ protocolsession.ProtocolSessionID) (protocolsession.ProtocolSessionID, error) {
	<-ctx.Done()
	return protocolsession.ProtocolSessionID{}, ctx.Err()
}

func (f *fakePreviewReader) OpenInteractiveRevision(ctx context.Context, file catalog.FileID) (transfer.OpenedRevision, error) {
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
				return sink.WriteRange(ctx, req.Offset, content.BorrowPlaintext(payload[req.Offset:req.End]))
			},
		}
		var out bytes.Buffer
		err := streamFilePreview(context.Background(), context.Background(), previewSource{reader: reader}, FilePreviewRequest{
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
		err := streamFilePreview(context.Background(), context.Background(), previewSource{reader: reader}, FilePreviewRequest{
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
		err := streamFilePreview(context.Background(), context.Background(), previewSource{reader: reader}, FilePreviewRequest{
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
		err := streamFilePreview(context.Background(), context.Background(), previewSource{reader: reader}, FilePreviewRequest{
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
		err = streamFilePreview(context.Background(), context.Background(), previewSource{reader: reader}, FilePreviewRequest{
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

func buildMultiWindowJPEG(tail []byte) []byte {
	var buf bytes.Buffer
	buf.Write([]byte{0xff, 0xd8}) // SOI
	// Two APP1 segments push the next marker past preview.HeaderWindowBytes (64 KiB).
	for _, segLen := range []uint16{0xff00, 0x0200} {
		buf.Write([]byte{0xff, 0xe1})
		var lenBytes [2]byte
		binary.BigEndian.PutUint16(lenBytes[:], segLen)
		buf.Write(lenBytes[:])
		buf.Write(make([]byte, int(segLen)-2))
	}
	buf.Write(tail)
	return buf.Bytes()
}

func jpegSOF0Tail(width, height uint16) []byte {
	var buf bytes.Buffer
	buf.Write([]byte{0xff, 0xc0, 0x00, 0x0b, 0x08})
	var dims [4]byte
	binary.BigEndian.PutUint16(dims[0:2], height)
	binary.BigEndian.PutUint16(dims[2:4], width)
	buf.Write(dims[:])
	buf.Write([]byte{0x01, 0x01, 0x11, 0x00, 0xff, 0xd9})
	return buf.Bytes()
}

func buildMultiWindowAPNG() []byte {
	writeChunk := func(buf *bytes.Buffer, kind string, body []byte) {
		var lenBytes [4]byte
		binary.BigEndian.PutUint32(lenBytes[:], uint32(len(body)))
		buf.Write(lenBytes[:])
		buf.WriteString(kind)
		buf.Write(body)
		buf.Write([]byte{0, 0, 0, 0})
	}
	var buf bytes.Buffer
	buf.Write([]byte{137, 80, 78, 71, 13, 10, 26, 10})
	var ihdr [13]byte
	binary.BigEndian.PutUint32(ihdr[0:4], 64)
	binary.BigEndian.PutUint32(ihdr[4:8], 64)
	ihdr[8], ihdr[9] = 8, 6
	writeChunk(&buf, "IHDR", ihdr[:])
	writeChunk(&buf, "tEXt", make([]byte, int(preview.HeaderWindowBytes)+1024))
	writeChunk(&buf, "acTL", make([]byte, 8))
	writeChunk(&buf, "IDAT", []byte{0x08, 0xd7, 0x63, 0x00, 0x00})
	writeChunk(&buf, "IEND", nil)
	return buf.Bytes()
}

func TestStreamFilePreviewAutoPhotoPreservesMultiWindowRuntimeErrors(t *testing.T) {
	validMultiWindow := buildMultiWindowJPEG(jpegSOF0Tail(64, 64))
	size := uint64(len(validMultiWindow))
	if size <= preview.HeaderWindowBytes {
		t.Fatalf("test JPEG must exceed HeaderWindowBytes: %d <= %d", size, preview.HeaderWindowBytes)
	}
	prevDesc := previewDescriptor(t, 2, 3, 10, size, 100, 0xaa)
	sameDesc := previewDescriptor(t, 2, 3, 11, size, 100, 0xaa)
	transportErr := errors.New("peer stream reset")

	runtimeCases := []struct {
		name        string
		window2Err  error
		wantTarget  error
		wantChanged bool
	}{
		{
			name:        "multi-window source drift stays ErrPreviewRevisionChanged",
			window2Err:  transfer.ErrBlockInvalidated,
			wantTarget:  ErrPreviewRevisionChanged,
			wantChanged: true,
		},
		{
			name:       "multi-window context cancellation is not deferred",
			window2Err: context.Canceled,
			wantTarget: context.Canceled,
		},
		{
			name:       "multi-window transport error is not deferred",
			window2Err: transportErr,
			wantTarget: transportErr,
		},
	}

	for _, tc := range runtimeCases {
		t.Run(tc.name, func(t *testing.T) {
			reader := &fakePreviewReader{
				openFn: func(_ context.Context, attempt int, _ catalog.FileID) (transfer.OpenedRevision, error) {
					return transfer.OpenedRevision{Handle: previewHandle(attempt), Descriptor: prevDesc}, nil
				},
				readFn: func(ctx context.Context, attempt int, _ transfer.RevisionHandle, _ content.FileRevisionDescriptor, req content.Range, sink transfer.RangeSink) error {
					if attempt == 2 {
						return tc.window2Err
					}
					return sink.WriteRange(ctx, req.Offset, content.BorrowPlaintext(validMultiWindow[req.Offset:req.End]))
				},
			}
			err := streamFilePreview(context.Background(), context.Background(), previewSource{reader: reader}, FilePreviewRequest{
				FileID:       prevDesc.FileID(),
				ExpectedSize: &size,
				Mode:         FilePreviewAutoPhoto,
			}, func(FilePreviewMeta) (io.Writer, error) {
				t.Fatal("onReady must not be called when second header window fails")
				return nil, nil
			})
			if !errors.Is(err, tc.wantTarget) {
				t.Fatalf("expected error matching %v, got %v", tc.wantTarget, err)
			}
			if errors.Is(err, ErrPreviewAutoDeferred) {
				t.Fatalf("runtime error must not be wrapped in ErrPreviewAutoDeferred: %v", err)
			}
			if errors.Is(err, ErrPreviewRevisionChanged) != tc.wantChanged {
				t.Fatalf("errors.Is(err, ErrPreviewRevisionChanged) = %v, want %v (err=%v)", errors.Is(err, ErrPreviewRevisionChanged), tc.wantChanged, err)
			}
			if reader.reads != 2 {
				t.Fatalf("expected 2 reads (window 0 + window 1), got %d", reader.reads)
			}
		})
	}

	t.Run("multi-window metadata-agreement reopen retries transparently then stays retryable", func(t *testing.T) {
		// 1. Transient reopen on window 1 succeeds on retry.
		reader := &fakePreviewReader{
			openFn: func(_ context.Context, attempt int, _ catalog.FileID) (transfer.OpenedRevision, error) {
				desc := prevDesc
				if attempt == 2 {
					desc = sameDesc
				}
				return transfer.OpenedRevision{Handle: previewHandle(attempt), Descriptor: desc}, nil
			},
			readFn: func(ctx context.Context, attempt int, _ transfer.RevisionHandle, _ content.FileRevisionDescriptor, req content.Range, sink transfer.RangeSink) error {
				if attempt == 2 {
					return content.NewRevisionReopenedError(prevDesc, sameDesc)
				}
				return sink.WriteRange(ctx, req.Offset, content.BorrowPlaintext(validMultiWindow[req.Offset:req.End]))
			},
		}
		var out bytes.Buffer
		if err := streamFilePreview(context.Background(), context.Background(), previewSource{reader: reader}, FilePreviewRequest{
			FileID:       prevDesc.FileID(),
			ExpectedSize: &size,
			Mode:         FilePreviewAutoPhoto,
		}, func(FilePreviewMeta) (io.Writer, error) {
			return &out, nil
		}); err != nil {
			t.Fatalf("expected transparent reopen retry to succeed, got %v", err)
		}
		if !bytes.Equal(out.Bytes(), validMultiWindow) || reader.opens != 2 {
			t.Fatalf("unexpected retry result: bytesMatch=%v opens=%d", bytes.Equal(out.Bytes(), validMultiWindow), reader.opens)
		}

		// 2. Repeated reopen stays ErrRevisionReopened without ErrPreviewAutoDeferred or ErrPreviewRevisionChanged.
		exhausted := &fakePreviewReader{
			openFn: func(_ context.Context, attempt int, _ catalog.FileID) (transfer.OpenedRevision, error) {
				return transfer.OpenedRevision{Handle: previewHandle(attempt), Descriptor: prevDesc}, nil
			},
			readFn: func(ctx context.Context, _ int, _ transfer.RevisionHandle, _ content.FileRevisionDescriptor, req content.Range, sink transfer.RangeSink) error {
				if req.Offset > 0 {
					return content.NewRevisionReopenedError(prevDesc, sameDesc)
				}
				return sink.WriteRange(ctx, req.Offset, content.BorrowPlaintext(validMultiWindow[req.Offset:req.End]))
			},
		}
		err := streamFilePreview(context.Background(), context.Background(), previewSource{reader: exhausted}, FilePreviewRequest{
			FileID:       prevDesc.FileID(),
			ExpectedSize: &size,
			Mode:         FilePreviewAutoPhoto,
		}, func(FilePreviewMeta) (io.Writer, error) {
			t.Fatal("onReady must not be called on exhausted reopen")
			return nil, nil
		})
		if !errors.Is(err, content.ErrRevisionReopened) || errors.Is(err, ErrPreviewAutoDeferred) || errors.Is(err, ErrPreviewRevisionChanged) {
			t.Fatalf("expected unwrapped ErrRevisionReopened, got %v", err)
		}
		if exhausted.opens != 2 {
			t.Fatalf("expected bounded 2 opens, got %d", exhausted.opens)
		}
	})

	contentCases := []struct {
		name           string
		payload        []byte
		wantUnderlying error
	}{
		{
			name:           "multi-window corrupt JPEG still defers in auto mode",
			payload:        buildMultiWindowJPEG([]byte{0xff, 0xd9}),
			wantUnderlying: ErrPreviewCorrupt,
		},
		{
			name:           "multi-window oversized JPEG still defers in auto mode",
			payload:        buildMultiWindowJPEG(jpegSOF0Tail(16384, 16384)),
			wantUnderlying: ErrPreviewTooLarge,
		},
		{
			name:           "multi-window APNG still defers in auto mode",
			payload:        buildMultiWindowAPNG(),
			wantUnderlying: ErrPreviewUnsupported,
		},
	}

	for _, tc := range contentCases {
		t.Run(tc.name, func(t *testing.T) {
			payloadSize := uint64(len(tc.payload))
			desc := previewDescriptor(t, 2, 4, 20, payloadSize, 100, 0xbb)
			reader := &fakePreviewReader{
				openFn: func(_ context.Context, attempt int, _ catalog.FileID) (transfer.OpenedRevision, error) {
					return transfer.OpenedRevision{Handle: previewHandle(attempt), Descriptor: desc}, nil
				},
				readFn: func(ctx context.Context, _ int, _ transfer.RevisionHandle, _ content.FileRevisionDescriptor, req content.Range, sink transfer.RangeSink) error {
					return sink.WriteRange(ctx, req.Offset, content.BorrowPlaintext(tc.payload[req.Offset:req.End]))
				},
			}
			err := streamFilePreview(context.Background(), context.Background(), previewSource{reader: reader}, FilePreviewRequest{
				FileID:       desc.FileID(),
				ExpectedSize: &payloadSize,
				Mode:         FilePreviewAutoPhoto,
			}, func(FilePreviewMeta) (io.Writer, error) {
				t.Fatal("onReady must not be called on rejected header")
				return nil, nil
			})
			if !errors.Is(err, ErrPreviewAutoDeferred) || !errors.Is(err, tc.wantUnderlying) {
				t.Fatalf("expected ErrPreviewAutoDeferred wrapping %v, got %v", tc.wantUnderlying, err)
			}
			if reader.reads != 2 {
				t.Fatalf("expected multi-window content rejection on window 1 (2 reads), got %d", reader.reads)
			}
		})
	}
}
