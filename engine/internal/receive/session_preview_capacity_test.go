package receive

import (
	"context"
	"errors"
	"fmt"
	"io"
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/content"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/session/protocolsession"
	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/core/transfer/revisionwait"
)

func previewCapacitySignal(t *testing.T, owner byte, delay time.Duration) *revisionwait.CapacitySignal {
	t.Helper()
	signal, err := revisionwait.NewCapacitySignal(delay, protocolsession.ProtocolSessionID{owner}, 7)
	if err != nil {
		t.Fatal(err)
	}
	return signal
}

func TestPreviewCapacityRetryPreservesRevisionRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		prev := previewDescriptor(t, 1, 2, 10, 1, 100, 0xaa)
		next := previewDescriptor(t, 1, 2, 11, 1, 100, 0xaa)
		hint := content.DefaultCapacityRetryAfter
		busy := previewCapacitySignal(t, 1, hint)
		reader := &fakePreviewReader{
			openFn: func(_ context.Context, attempt int, _ catalog.FileID) (transfer.OpenedRevision, error) {
				switch attempt {
				case 1:
					return transfer.OpenedRevision{}, busy
				case 2:
					return transfer.OpenedRevision{Handle: previewHandle(attempt), Descriptor: prev}, nil
				default:
					return transfer.OpenedRevision{Handle: previewHandle(attempt), Descriptor: next}, nil
				}
			},
			readFn: func(ctx context.Context, attempt int, _ transfer.RevisionHandle, _ content.FileRevisionDescriptor, _ content.Range, sink transfer.RangeSink) error {
				if attempt == 1 {
					return content.NewRevisionReopenedError(prev, next)
				}
				return sink.WriteRange(ctx, 0, []byte("a"))
			},
		}
		stream, err := diagnostics.NewStream(8, nil)
		if err != nil {
			t.Fatal(err)
		}
		ready := 0
		start := time.Now()
		err = streamFilePreview(t.Context(), t.Context(), previewSource{reader: reader, diagnostics: stream.Sink()},
			FilePreviewRequest{FileID: prev.FileID(), Mode: FilePreviewManual, AllowText: true},
			func(FilePreviewMeta) (io.Writer, error) {
				ready++
				return io.Discard, nil
			})
		stream.Close()
		elapsed := time.Since(start)
		if err != nil || reader.opens != 3 || ready != 1 || len(reader.release) != 2 ||
			elapsed < hint || elapsed > hint+revisionwait.DefaultAdditiveJitterLimit {
			t.Fatalf("err=%v opens=%d ready=%d releases=%v elapsed=%v", err, reader.opens, ready, reader.release, elapsed)
		}
		if record := <-stream.Records(); record.Correlation().Get("protocol_operation_id").Text() != "7" {
			t.Fatal("capacity decision lost the authenticated operation")
		}
	})
}

func TestPreviewCapacityBoundaries(t *testing.T) {
	const hint = 100 * time.Millisecond
	busy := previewCapacitySignal(t, 1, hint)
	long := previewCapacitySignal(t, 1, revisionwait.MaximumRetryHint)
	foreign := previewCapacitySignal(t, 2, hint)
	wrapped := fmt.Errorf("diagnostic: %w", busy)
	for _, tc := range []struct {
		name          string
		mode          FilePreviewMode
		openErr, want error
		opens         int
		cancelAfter   time.Duration
	}{
		{"auto defers", FilePreviewAutoPhoto, busy, ErrPreviewAutoDeferred, 1, 0},
		{"manual retries once", FilePreviewManual, busy, busy, 2, 0},
		{"cancel during backoff", FilePreviewManual, busy, context.Canceled, 1, hint / 2},
		{"expensive hint", FilePreviewManual, long, long, 1, 0},
		{"foreign signal", FilePreviewManual, foreign, foreign, 1, 0},
		{"wrapped signal", FilePreviewManual, wrapped, wrapped, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				reader := &fakePreviewReader{openFn: func(context.Context, int, catalog.FileID) (transfer.OpenedRevision, error) {
					return transfer.OpenedRevision{}, tc.openErr
				}}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if tc.cancelAfter > 0 {
					time.AfterFunc(tc.cancelAfter, cancel)
				}
				start := time.Now()
				err := streamFilePreview(ctx, t.Context(), previewSource{reader: reader},
					FilePreviewRequest{FileID: catalog.FileID{1}, Mode: tc.mode}, nil)
				if !errors.Is(err, tc.want) || reader.opens != tc.opens || len(reader.release) != 0 {
					t.Fatalf("err=%v opens=%d releases=%v", err, reader.opens, reader.release)
				}
				if elapsed := time.Since(start); tc.opens == 1 && elapsed != tc.cancelAfter {
					t.Fatalf("blocked for %v, want %v", elapsed, tc.cancelAfter)
				}
			})
		})
	}
}

type replacedPreviewReader struct{ *fakePreviewReader }

func (r replacedPreviewReader) ProtocolSessionID() protocolsession.ProtocolSessionID {
	if r.opens > 0 {
		return protocolsession.ProtocolSessionID{2}
	}
	return protocolsession.ProtocolSessionID{1}
}

func TestPreviewRetriesImmediatelyOnReplacementBeforeHeaders(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		busy := previewCapacitySignal(t, 1, revisionwait.MaximumRetryHint)
		desc := previewDescriptor(t, 1, 2, 10, 0, 100, 0xaa)
		reader := replacedPreviewReader{&fakePreviewReader{
			openFn: func(_ context.Context, attempt int, _ catalog.FileID) (transfer.OpenedRevision, error) {
				if attempt == 1 {
					return transfer.OpenedRevision{}, busy
				}
				return transfer.OpenedRevision{Handle: previewHandle(attempt), Descriptor: desc}, nil
			},
		}}
		start := time.Now()
		err := streamFilePreview(t.Context(), t.Context(), previewSource{reader: reader},
			FilePreviewRequest{FileID: desc.FileID(), Mode: FilePreviewManual, AllowText: true},
			func(FilePreviewMeta) (io.Writer, error) { return io.Discard, nil })
		if err != nil || time.Since(start) != 0 || reader.opens != 2 || len(reader.release) != 1 {
			t.Fatalf("err=%v elapsed=%v opens=%d releases=%v", err, time.Since(start), reader.opens, reader.release)
		}
	})
}

type waitingPreviewReader struct {
	*fakePreviewReader
	confirmation chan revisionwait.ReleaseOutcome
	turn         context.Context
	replace      <-chan time.Time
}

func (r *waitingPreviewReader) PrioritizeRevisionRetry(ctx context.Context, _ protocolsession.ProtocolSessionID) <-chan revisionwait.ReleaseOutcome {
	r.turn = ctx
	return r.confirmation
}

func (r *waitingPreviewReader) WaitSessionChange(ctx context.Context, _ protocolsession.ProtocolSessionID) (protocolsession.ProtocolSessionID, error) {
	select {
	case <-ctx.Done():
		return protocolsession.ProtocolSessionID{}, ctx.Err()
	case <-r.replace:
		return protocolsession.ProtocolSessionID{2}, nil
	}
}

func TestPreviewWaitsForHintAndReleaseWithinOneBudget(t *testing.T) {
	const hint = content.DefaultCapacityRetryAfter
	const early, late = 100 * time.Millisecond, 600 * time.Millisecond
	const nearBudget = previewCapacityBudget - time.Millisecond
	for _, tc := range []struct {
		name     string
		hint, at time.Duration
		result   revisionwait.ReleaseOutcome
		want     time.Duration
	}{
		{"early confirmation", hint, early, revisionwait.ReleaseConfirmed, hint},
		{"late confirmation", hint, late, revisionwait.ReleaseConfirmed, late},
		{"no confirmation", hint, late, revisionwait.ReleaseUnconfirmed, late},
		{"no room for jitter", nearBudget, early, revisionwait.ReleaseConfirmed, nearBudget},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				busy := previewCapacitySignal(t, 1, tc.hint)
				desc := previewDescriptor(t, 1, 2, 10, 0, 100, 0xaa)
				r := &waitingPreviewReader{fakePreviewReader: &fakePreviewReader{}, confirmation: make(chan revisionwait.ReleaseOutcome, 1)}
				start := time.Now()
				time.AfterFunc(tc.at, func() { r.confirmation <- tc.result })
				r.openFn = func(ctx context.Context, attempt int, _ catalog.FileID) (transfer.OpenedRevision, error) {
					if attempt == 1 {
						return transfer.OpenedRevision{}, busy
					}
					if elapsed := time.Since(start); elapsed != tc.want || r.turn == nil || r.turn.Err() != nil {
						t.Fatalf("retry after %v, want %v with priority", elapsed, tc.want)
					}
					// Neither a slow OPEN nor the preview body may hold the download gate indefinitely.
					time.Sleep(previewCapacityBudget)
					if ctx.Err() != nil || r.turn.Err() == nil {
						t.Fatal("preview lifetime coupled to turn")
					}
					return transfer.OpenedRevision{Handle: previewHandle(attempt), Descriptor: desc}, nil
				}
				err := streamFilePreview(t.Context(), t.Context(), previewSource{reader: r},
					FilePreviewRequest{FileID: desc.FileID(), Mode: FilePreviewManual, AllowText: true},
					func(FilePreviewMeta) (io.Writer, error) { return io.Discard, nil })
				if err != nil || r.opens != 2 || len(r.release) != 1 {
					t.Fatalf("preview err=%v opens=%d", err, r.opens)
				}
			})
		})
	}
}

func TestPreviewReleasesPriorityOnExit(t *testing.T) {
	const afterHint = 600 * time.Millisecond
	for _, tc := range []struct {
		name string
		want time.Duration
	}{
		{"cancel", afterHint},
		{"replace", afterHint},
		{"timeout", previewCapacityBudget},
		{"ready", afterHint},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				desc := previewDescriptor(t, 1, 2, 10, 0, 100, 0xaa)
				busy := previewCapacitySignal(t, 1, content.DefaultCapacityRetryAfter)
				r := &waitingPreviewReader{fakePreviewReader: &fakePreviewReader{}, confirmation: make(chan revisionwait.ReleaseOutcome, 1)}
				r.openFn = func(_ context.Context, attempt int, _ catalog.FileID) (transfer.OpenedRevision, error) {
					if attempt == 1 {
						return transfer.OpenedRevision{}, busy
					}
					return transfer.OpenedRevision{Handle: previewHandle(attempt), Descriptor: desc}, nil
				}
				var wantErr error
				switch tc.name {
				case "cancel":
					time.AfterFunc(afterHint, cancel)
					wantErr = context.Canceled
				case "replace":
					r.replace = time.After(afterHint)
				case "ready":
					time.AfterFunc(afterHint, func() { r.confirmation <- revisionwait.ReleaseConfirmed })
				case "timeout":
					wantErr = busy
				}
				start := time.Now()
				err := streamFilePreview(ctx, ctx, previewSource{reader: r}, FilePreviewRequest{FileID: desc.FileID(), Mode: FilePreviewManual, AllowText: true},
					func(FilePreviewMeta) (io.Writer, error) {
						if r.turn.Err() == nil {
							t.Fatal("body streaming still blocks downloads")
						}
						return io.Discard, nil
					})
				if !errors.Is(err, wantErr) || time.Since(start) != tc.want || r.turn == nil || r.turn.Err() == nil || (wantErr != nil && r.opens != 1) {
					t.Fatalf("err=%v opens=%d elapsed=%v", err, r.opens, time.Since(start))
				}
			})
		})
	}
}
