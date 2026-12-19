package receive

import (
	"bytes"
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
	"github.com/windshare/windshare/engine/internal/preview"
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
				return sink.WriteRange(ctx, 0, content.BorrowPlaintext([]byte("a")))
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
			elapsed != hint {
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
	replaced     bool
	sessionErr   error
}

func (r *waitingPreviewReader) PrioritizeRevisionRetry(ctx context.Context, _ *revisionwait.CapacitySignal) *revisionwait.RetryTurn {
	r.turn = ctx
	return &revisionwait.RetryTurn{WatchRelease: func() <-chan revisionwait.ReleaseOutcome {
		select {
		case <-r.confirmation:
			return nil
		default:
			return r.confirmation
		}
	}}
}

func (r *waitingPreviewReader) ProtocolSessionID() protocolsession.ProtocolSessionID {
	if r.replaced {
		return protocolsession.ProtocolSessionID{2}
	}
	return r.fakePreviewReader.ProtocolSessionID()
}

func (r *waitingPreviewReader) WaitSessionChange(ctx context.Context, _ protocolsession.ProtocolSessionID) (protocolsession.ProtocolSessionID, error) {
	select {
	case <-ctx.Done():
		return protocolsession.ProtocolSessionID{}, ctx.Err()
	case <-r.replace:
		r.replaced = r.sessionErr == nil
		return r.ProtocolSessionID(), r.sessionErr
	}
}

func TestPreviewProbesAtSenderHintEvenWithPendingRelease(t *testing.T) {
	const hint = content.DefaultCapacityRetryAfter
	const early, late = 100 * time.Millisecond, 600 * time.Millisecond
	const nearBudget = previewCapacityBudget - time.Millisecond
	for _, tc := range []struct {
		name     string
		hint, at time.Duration
		result   revisionwait.ReleaseOutcome
	}{
		{"early confirmation", hint, early, revisionwait.ReleaseConfirmed},
		{"late confirmation", hint, late, revisionwait.ReleaseConfirmed},
		{"no confirmation", hint, late, revisionwait.ReleaseUnconfirmed},
		{"no room for jitter", nearBudget, early, revisionwait.ReleaseConfirmed},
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
					if elapsed := time.Since(start); elapsed != tc.hint || r.turn == nil || r.turn.Err() != nil {
						t.Fatalf("retry after %v, want %v with priority", elapsed, tc.hint)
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
		{"no release candidate", content.DefaultCapacityRetryAfter},
		{"replaced during probe without release", content.DefaultCapacityRetryAfter},
		{"caller deadline", afterHint},
		{"cancel", afterHint},
		{"replace", afterHint},
		{"timeout", previewCapacityBudget},
		{"closed", afterHint},
		{"unconfirmed", afterHint},
		{"ready", afterHint},
		{"slow body", afterHint + previewCapacityBudget},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if tc.name == "caller deadline" {
					var stop context.CancelFunc
					ctx, stop = context.WithTimeout(ctx, afterHint)
					defer stop()
				}
				desc := previewDescriptor(t, 1, 2, 10, 1, 100, 0xaa)
				busy := previewCapacitySignal(t, 1, content.DefaultCapacityRetryAfter)
				r := &waitingPreviewReader{fakePreviewReader: &fakePreviewReader{}, confirmation: make(chan revisionwait.ReleaseOutcome, 1)}
				r.readFn = func(ctx context.Context, _ int, _ transfer.RevisionHandle, _ content.FileRevisionDescriptor, _ content.Range, sink transfer.RangeSink) error {
					if r.turn.Err() == nil {
						t.Fatal("first content read still blocks downloads")
					}
					if tc.name == "slow body" {
						time.Sleep(previewCapacityBudget)
					}
					return sink.WriteRange(ctx, 0, content.BorrowPlaintext([]byte("a")))
				}
				r.openFn = func(_ context.Context, attempt int, _ catalog.FileID) (transfer.OpenedRevision, error) {
					if attempt == 2 && tc.name == "replaced during probe without release" {
						r.replaced = true
					}
					if attempt <= 2 {
						return transfer.OpenedRevision{}, busy
					}
					if r.replaced && r.turn.Err() == nil {
						t.Fatal("old session still had priority on replacement OPEN")
					}
					return transfer.OpenedRevision{Handle: previewHandle(attempt), Descriptor: desc}, nil
				}
				var wantErr error
				switch tc.name {
				case "no release candidate":
					r.confirmation = nil
					wantErr = busy
				case "replaced during probe without release":
					r.confirmation = nil
				case "caller deadline":
					wantErr = context.DeadlineExceeded
				case "cancel":
					time.AfterFunc(afterHint, cancel)
					wantErr = context.Canceled
				case "replace":
					r.replace = time.After(afterHint)
				case "closed":
					r.sessionErr = revisionwait.ErrSessionEnded
					r.replace = time.After(afterHint)
					wantErr = r.sessionErr
				case "unconfirmed":
					time.AfterFunc(afterHint, func() { r.confirmation <- revisionwait.ReleaseUnconfirmed })
					wantErr = busy
				case "ready", "slow body":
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
				wantOpens := 3
				if wantErr != nil {
					wantOpens = 2
				}
				if !errors.Is(err, wantErr) || time.Since(start) != tc.want || r.turn == nil || r.turn.Err() == nil || r.opens != wantOpens {
					t.Fatalf("err=%v opens=%d elapsed=%v", err, r.opens, time.Since(start))
				}
			})
		})
	}
}

func TestPreviewExtraAttemptRequiresFreshReleaseAndLatestHint(t *testing.T) {
	const hint = content.DefaultCapacityRetryAfter
	const slowHint = 700 * time.Millisecond
	const rpc = 100 * time.Millisecond
	const late = 600 * time.Millisecond
	const early = 100 * time.Millisecond
	for _, tc := range []struct {
		name                             string
		confirmedAt, secondHint, latency time.Duration
		opens                            int
		elapsed                          time.Duration
	}{
		{"release after backoff", late, hint, 0, 3, late},
		{"longer second hint", late, slowHint, 0, 3, hint + slowHint},
		{"confirmation during first retry", hint + rpc/2, hint, rpc, 3, hint + rpc + hint},
		{"confirmation already used", early, hint, 0, 2, hint},
		{"no remaining time", late, previewCapacityBudget - hint, 0, 2, hint},
		{"retry RPC consumed margin", late, previewCapacityBudget - hint - rpc/2, rpc, 2, hint + rpc},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				first := previewCapacitySignal(t, 1, hint)
				second, err := revisionwait.NewCapacitySignal(tc.secondHint, first.ProtocolSession(), 8)
				if err != nil {
					t.Fatal(err)
				}
				r := &waitingPreviewReader{fakePreviewReader: &fakePreviewReader{}, confirmation: make(chan revisionwait.ReleaseOutcome, 1)}
				time.AfterFunc(tc.confirmedAt, func() { r.confirmation <- revisionwait.ReleaseConfirmed })
				start := time.Now()
				r.openFn = func(_ context.Context, attempt int, _ catalog.FileID) (transfer.OpenedRevision, error) {
					if attempt == 1 {
						return transfer.OpenedRevision{}, first
					}
					if r.turn == nil || r.turn.Err() != nil {
						t.Fatal("retry lost priority")
					}
					if attempt == 2 {
						if elapsed := time.Since(start); elapsed != hint {
							t.Fatalf("initial retry at %v", elapsed)
						}
						time.Sleep(tc.latency)
					}
					return transfer.OpenedRevision{}, second
				}
				err = streamFilePreview(t.Context(), t.Context(), previewSource{reader: r},
					FilePreviewRequest{FileID: catalog.FileID{1}, Mode: FilePreviewManual}, nil)
				if err != second || r.opens != tc.opens || time.Since(start) != tc.elapsed || r.turn.Err() == nil {
					t.Fatalf("err=%v opens=%d elapsed=%v", err, r.opens, time.Since(start))
				}
			})
		})
	}
}

type delayedPreviewRegistration struct{ *waitingPreviewReader }

func (r delayedPreviewRegistration) PrioritizeRevisionRetry(ctx context.Context, signal *revisionwait.CapacitySignal) *revisionwait.RetryTurn {
	time.Sleep(content.DefaultCapacityRetryAfter)
	return r.waitingPreviewReader.PrioritizeRevisionRetry(ctx, signal)
}

func TestPreviewRegistrationSharesCapacityDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const hint = content.DefaultCapacityRetryAfter
		first := previewCapacitySignal(t, 1, hint)
		second := previewCapacitySignal(t, 1, previewCapacityBudget-hint-hint/2)
		r := delayedPreviewRegistration{&waitingPreviewReader{
			fakePreviewReader: &fakePreviewReader{}, confirmation: make(chan revisionwait.ReleaseOutcome, 1),
		}}
		var deniedAt time.Time
		r.openFn = func(_ context.Context, attempt int, _ catalog.FileID) (transfer.OpenedRevision, error) {
			if attempt == 1 {
				return transfer.OpenedRevision{}, first
			}
			deniedAt = time.Now()
			return transfer.OpenedRevision{}, second
		}
		err := streamFilePreview(t.Context(), t.Context(), previewSource{reader: r},
			FilePreviewRequest{FileID: catalog.FileID{1}, Mode: FilePreviewManual}, nil)
		if err != second || r.opens != 2 || time.Since(deniedAt) != 0 || r.turn.Err() == nil {
			t.Fatalf("unaffordable retry held priority for %v, opens=%d err=%v", time.Since(deniedAt), r.opens, err)
		}
	})
}

func TestPreviewDoesNotRestartAfterPublishingHeaders(t *testing.T) {
	const size = preview.HeaderWindowBytes + 1
	desc := previewDescriptor(t, 1, 2, 10, size, 100, 0xaa)
	busy := previewCapacitySignal(t, 1, content.DefaultCapacityRetryAfter)
	header := make([]byte, preview.HeaderWindowBytes)
	copy(header, append([]byte{0xff, 0xd8}, jpegSOF0Tail(64, 64)...))
	var body bytes.Buffer
	reader := &fakePreviewReader{
		openFn: func(_ context.Context, attempt int, _ catalog.FileID) (transfer.OpenedRevision, error) {
			return transfer.OpenedRevision{Handle: previewHandle(attempt), Descriptor: desc}, nil
		},
		readFn: func(ctx context.Context, _ int, _ transfer.RevisionHandle, _ content.FileRevisionDescriptor, span content.Range, sink transfer.RangeSink) error {
			if span.Offset == 0 {
				return sink.WriteRange(ctx, 0, content.BorrowPlaintext(header))
			}
			return busy
		},
	}
	err := streamFilePreview(t.Context(), t.Context(), previewSource{reader: reader},
		FilePreviewRequest{FileID: desc.FileID(), Mode: FilePreviewManual},
		func(FilePreviewMeta) (io.Writer, error) { return &body, nil })
	if err != busy || reader.opens != 1 || len(reader.release) != 1 || !bytes.Equal(body.Bytes(), header) {
		t.Fatalf("err=%v opens=%d releases=%d bytes=%d", err, reader.opens, len(reader.release), body.Len())
	}
}
