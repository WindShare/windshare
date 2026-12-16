package transfer

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/content"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/session/protocolsession"
	"github.com/windshare/windshare/core/transfer/fault"
	"github.com/windshare/windshare/core/transfer/ordinaryoutput"
	"github.com/windshare/windshare/core/transfer/revisionwait"
)

type deadlineRevisionClient struct{ *jobRevisionClient }

func (client deadlineRevisionClient) ReleaseRevision(ctx context.Context, handle RevisionHandle) error {
	_ = client.jobRevisionClient.ReleaseRevision(ctx, handle)
	<-ctx.Done()
	return ctx.Err()
}

func TestPublishedOutputSurvivesRemoteCleanupDeadline(t *testing.T) {
	for _, finalizeFails := range []bool{false, true} {
		name := "published"
		if finalizeFails {
			name = "output finalization still authoritative"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				output := newJobOutput(transferID[catalog.ShareInstance](91))
				revisions := &jobRevisionClient{}
				job, file := branchJob(t, output, revisions, scriptedRangeReader{})
				job.revisions = deadlineRevisionClient{revisions}
				job.settlementTimeout = time.Second
				if finalizeFails {
					output.finishErr = outputFailure(fault.ScopeOutputPause, fault.OutputStateIO, errors.New("journal cannot commit"))
				}
				stream := newTestDiagnosticsStream(t)
				job.diagnostics = stream.Sink()

				result := job.Run(context.Background())
				wantOutcome := DirectTreeOutcomeSuccess
				if finalizeFails {
					wantOutcome = DirectTreeOutcomePaused
				}
				if result.Outcome != wantOutcome || result.SucceededFiles != 1 || len(result.Files) != 0 ||
					result.TerminationCause != nil || output.completeCalls != 1 || output.pauseCalls != 0 {
					t.Fatalf("publication outcome=%+v output=%+v", result, output)
				}
				if (result.SettlementFailure != nil) != finalizeFails {
					t.Fatalf("output finalization lost authority: %+v", result)
				}
				if len(result.RevisionCleanupFailures) != 1 || len(revisions.released) != 1 {
					t.Fatalf("cleanup ownership lost: result=%+v released=%v", result, revisions.released)
				}
				cleanup := result.RevisionCleanupFailures[0]
				if cleanup.FileID != file || cleanup.Interruption != TransferInterruptionDeadline ||
					!errors.Is(cleanup.Cause, context.DeadlineExceeded) {
					t.Fatalf("cleanup diagnostic=%+v", cleanup)
				}
				var cleanupRec diagnostics.Record
				for _, rec := range drainTestDiagnostics(stream) {
					if rec.Payload().Get("stage").Text() == TransferRevisionCleanupSettled.DiagnosticName() {
						cleanupRec = rec
					}
				}
				wantJobID := diagnostics.Identity(result.TransferJobID.Bytes()).Text()
				if !cleanupRec.Valid() || cleanupRec.Payload().Get("transfer_job_id").Text() != wantJobID ||
					!cleanupRec.Payload().Get("failed").Bool() ||
					cleanupRec.Payload().Get("file_selection").Text() != FileSelectionInherited.DiagnosticName() ||
					cleanupRec.Payload().Get("interruption").Text() != "2" {
					t.Fatalf("cleanup trace=%+v", cleanupRec)
				}
			})
		})
	}
}

type blockingReleaseRevisionClient struct {
	*jobRevisionClient
	onRelease func(context.Context, RevisionHandle) error
}

func (client blockingReleaseRevisionClient) ReleaseRevision(ctx context.Context, handle RevisionHandle) error {
	_ = client.jobRevisionClient.ReleaseRevision(ctx, handle)
	return client.onRelease(ctx, handle)
}

func TestCanceledTransferRelinquishesRevisionWithoutWaitingForSettlementTimeout(t *testing.T) {
	t.Run("canceled during transfer skips remote wait", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			output := newJobOutput(transferID[catalog.ShareInstance](92))
			revisions := &jobRevisionClient{}
			job, file := branchJob(t, output, revisions, scriptedRangeReader{})
			job.settlementTimeout = DefaultOutputSettlementTimeout

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			output.transactionScript.afterWrite = cancel
			output.transactionScript.pausePersistsPending = true

			var releaseCtxErr error
			job.revisions = blockingReleaseRevisionClient{
				jobRevisionClient: revisions,
				onRelease: func(releaseCtx context.Context, _ RevisionHandle) error {
					releaseCtxErr = releaseCtx.Err()
					<-releaseCtx.Done()
					return releaseCtx.Err()
				},
			}

			started := time.Now()
			result := job.Run(ctx)
			elapsed := time.Since(started)
			if elapsed >= time.Second {
				t.Fatalf("canceled release stalled for %v", elapsed)
			}
			if !errors.Is(releaseCtxErr, context.Canceled) {
				t.Fatalf("release ctx err = %v, want context.Canceled", releaseCtxErr)
			}
			if result.Outcome != DirectTreeOutcomePaused || result.SettlementFailure != nil ||
				len(revisions.released) != 1 || len(result.RevisionCleanupFailures) != 1 {
				t.Fatalf("result=%+v released=%v", result, revisions.released)
			}
			cleanup := result.RevisionCleanupFailures[0]
			if cleanup.FileID != file || cleanup.Interruption != TransferInterruptionCanceled ||
				!errors.Is(cleanup.Cause, context.Canceled) {
				t.Fatalf("cleanup diagnostic=%+v", cleanup)
			}
		})
	})

	t.Run("nil release on canceled run records no cleanup failure", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			output := newJobOutput(transferID[catalog.ShareInstance](93))
			revisions := &jobRevisionClient{}
			job, _ := branchJob(t, output, revisions, scriptedRangeReader{})

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			output.transactionScript.afterWrite = cancel
			output.transactionScript.pausePersistsPending = true

			result := job.Run(ctx)
			if result.Outcome != DirectTreeOutcomePaused || len(revisions.released) != 1 ||
				len(result.RevisionCleanupFailures) != 0 {
				t.Fatalf("result=%+v released=%v", result, revisions.released)
			}
		})
	})

	t.Run("cancel mid-release interrupts wait promptly", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			output := newJobOutput(transferID[catalog.ShareInstance](94))
			revisions := &jobRevisionClient{}
			job, _ := branchJob(t, output, revisions, scriptedRangeReader{})
			job.settlementTimeout = DefaultOutputSettlementTimeout

			ctx, cancel := context.WithCancel(context.Background())
			entered := make(chan struct{})
			job.revisions = blockingReleaseRevisionClient{
				jobRevisionClient: revisions,
				onRelease: func(releaseCtx context.Context, _ RevisionHandle) error {
					close(entered)
					<-releaseCtx.Done()
					return releaseCtx.Err()
				},
			}

			done := make(chan JobResult, 1)
			go func() { done <- job.Run(ctx) }()
			<-entered
			started := time.Now()
			cancel()
			result := <-done
			if elapsed := time.Since(started); elapsed >= time.Second {
				t.Fatalf("mid-release cancellation stalled for %v", elapsed)
			}
			if len(revisions.released) != 1 || len(result.RevisionCleanupFailures) != 1 ||
				result.RevisionCleanupFailures[0].Interruption != TransferInterruptionCanceled {
				t.Fatalf("result=%+v released=%v", result, revisions.released)
			}
		})
	})

	t.Run("mid-release parent deadline preserves DeadlineExceeded", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			output := newJobOutput(transferID[catalog.ShareInstance](95))
			revisions := &jobRevisionClient{}
			job, file := branchJob(t, output, revisions, scriptedRangeReader{})
			job.settlementTimeout = DefaultOutputSettlementTimeout
			stream := newTestDiagnosticsStream(t)
			job.diagnostics = stream.Sink()

			type ctxKey struct{}
			customDeadlineCause := errors.New("caller timeout cause")
			parent, cancel := context.WithTimeoutCause(
				context.WithValue(context.Background(), ctxKey{}, "trace-value"),
				200*time.Millisecond,
				customDeadlineCause,
			)
			defer cancel()

			var observedValue any
			var observedErr, observedCause error
			job.revisions = blockingReleaseRevisionClient{
				jobRevisionClient: revisions,
				onRelease: func(releaseCtx context.Context, _ RevisionHandle) error {
					observedValue = releaseCtx.Value(ctxKey{})
					<-releaseCtx.Done()
					observedErr = releaseCtx.Err()
					observedCause = context.Cause(releaseCtx)
					return releaseCtx.Err()
				},
			}

			result := job.Run(parent)
			if observedValue != "trace-value" {
				t.Fatalf("release ctx value = %v, want trace-value", observedValue)
			}
			if observedErr != context.DeadlineExceeded || observedCause != context.DeadlineExceeded {
				t.Fatalf("release ctx err=%v cause=%v, want context.DeadlineExceeded", observedErr, observedCause)
			}
			if len(revisions.released) != 1 || len(result.RevisionCleanupFailures) != 1 {
				t.Fatalf("result=%+v released=%v", result, revisions.released)
			}
			cleanup := result.RevisionCleanupFailures[0]
			if cleanup.FileID != file || cleanup.Interruption != TransferInterruptionDeadline ||
				!errors.Is(cleanup.Cause, context.DeadlineExceeded) {
				t.Fatalf("cleanup diagnostic=%+v", cleanup)
			}
			var cleanupRec diagnostics.Record
			for _, rec := range drainTestDiagnostics(stream) {
				if rec.Payload().Get("stage").Text() == TransferRevisionCleanupSettled.DiagnosticName() {
					cleanupRec = rec
				}
			}
			if !cleanupRec.Valid() || cleanupRec.Payload().Get("interruption").Text() != "2" {
				t.Fatalf("cleanup trace=%+v", cleanupRec)
			}
		})
	})

	t.Run("sibling BoundaryError cancel cause is stripped from release context", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			output := newJobOutput(transferID[catalog.ShareInstance](96))
			revisions := &jobRevisionClient{}
			job, _ := branchJob(t, output, revisions, scriptedRangeReader{})
			job.settlementTimeout = DefaultOutputSettlementTimeout

			siblingFault := sourceUnavailableFailure(errors.New("sibling failed"))
			parent, cancel := context.WithCancelCause(context.Background())
			cancel(siblingFault)

			releaseCtx, stop := job.newRevisionReleaseContext(parent)
			defer stop()
			if releaseCtx.Err() != context.Canceled || context.Cause(releaseCtx) != context.Canceled {
				t.Fatalf("release ctx err=%v cause=%v, want standard context.Canceled", releaseCtx.Err(), context.Cause(releaseCtx))
			}
			if fault.ContextCause(releaseCtx) != nil {
				t.Fatalf("leaked sibling boundary error: %v", fault.ContextCause(releaseCtx))
			}
		})
	})
}

type gatedDirectoryCatalog struct {
	CatalogReader
	gateDir catalog.DirectoryID
	ready   <-chan struct{}
}

func (c gatedDirectoryCatalog) OpenDirectoryPages(
	ctx context.Context,
	directory catalog.DirectoryID,
	mode catalog.PageReadMode,
) (catalog.DirectoryPageCursor, error) {
	if directory == c.gateDir {
		select {
		case <-c.ready:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return c.CatalogReader.OpenDirectoryPages(ctx, directory, mode)
}

type blockingUntilCanceledRangeReader struct {
	once    sync.Once
	entered chan struct{}
}

func (r *blockingUntilCanceledRangeReader) ReadRange(
	ctx context.Context,
	_ RevisionHandle,
	_ content.FileRevisionDescriptor,
	_ content.Range,
	_ RangeSink,
) error {
	r.once.Do(func() { close(r.entered) })
	<-ctx.Done()
	return ctx.Err()
}

func TestDiscoveryFailureReleasesActiveRevisionWithLiveCallerContext(t *testing.T) {
	newDiscoveryFailureJob := func(
		t *testing.T,
		seed byte,
		childFailure error,
		admitFailure error,
		onRelease func(context.Context, RevisionHandle) error,
	) (*TransferJob, *jobRevisionClient, catalog.FileID, RevisionHandle) {
		t.Helper()
		share := transferID[catalog.ShareInstance](seed)
		root := transferID[catalog.DirectoryID](seed + 1)
		child := transferID[catalog.DirectoryID](seed + 2)
		file := transferID[catalog.FileID](seed + 3)
		handle := transferID[RevisionHandle](seed + 4)
		descriptor := jobDescriptor(t, share, file, 1, uint64(catalog.MinChunkSize))
		opened, err := NewOpenedRevision(handle, descriptor)
		if err != nil {
			t.Fatal(err)
		}
		rules, err := NewSelectionRules(true, nil)
		if err != nil {
			t.Fatal(err)
		}
		snapshots := map[catalog.DirectoryID]catalog.DirectorySnapshot{
			root: jobSnapshot(
				t, share, root, 1,
				jobEntry(t, file, "active.bin", uint64(catalog.MinChunkSize)),
				jobDirectoryEntry(t, child, "child"),
			),
		}
		failures := make(map[catalog.DirectoryID]error)
		if childFailure != nil {
			failures[child] = childFailure
		} else {
			snapshots[child] = jobSnapshot(t, share, child, 2)
		}
		output := newJobOutput(share)
		if admitFailure != nil {
			output.ensureFailures = map[string]error{"windshare/child": admitFailure}
		}
		revisions := &jobRevisionClient{
			opened:   map[catalog.FileID]OpenedRevision{file: opened},
			failures: make(map[catalog.FileID]error),
		}
		workerEntered := make(chan struct{})
		job, err := newTestTransferJob(t, testTransferJobConfig{
			ShareInstance: share, SyntheticRoot: root, Rules: rules,
			Catalog: gatedDirectoryCatalog{
				CatalogReader: failingCatalog{snapshots: snapshots, failures: failures},
				gateDir:       child,
				ready:         workerEntered,
			},
			Revisions: blockingReleaseRevisionClient{
				jobRevisionClient: revisions,
				onRelease:         onRelease,
			},
			Blocks:            &blockingUntilCanceledRangeReader{entered: workerEntered},
			Materializer:      output,
			SettlementTimeout: DefaultOutputSettlementTimeout,
		})
		if err != nil {
			t.Fatal(err)
		}
		return job, revisions, file, handle
	}

	t.Run("catalog integrity failure against live session sends release without caller interruption", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var releaseCtxErr error
			var releaseHasDeadline bool
			job, revisions, file, handle := newDiscoveryFailureJob(
				t, 0xa0,
				catalogIntegrityFailure(ErrCatalogIdentity),
				nil,
				func(releaseCtx context.Context, _ RevisionHandle) error {
					releaseCtxErr = releaseCtx.Err()
					_, releaseHasDeadline = releaseCtx.Deadline()
					return nil
				},
			)
			stream := newTestDiagnosticsStream(t)
			job.diagnostics = stream.Sink()

			result := job.Run(context.Background())
			if releaseCtxErr != nil || !releaseHasDeadline {
				t.Fatalf("release ctx err=%v hasDeadline=%t, want live bounded context", releaseCtxErr, releaseHasDeadline)
			}
			wantFault := mustCatalogFault(fault.ScopeSessionTerminal, fault.CatalogInvalidGeneration)
			if result.Outcome != DirectTreeOutcomePaused || result.TerminationFault != wantFault ||
				result.TerminationInterruption != 0 || len(revisions.released) != 1 || revisions.released[0] != handle ||
				len(result.RevisionCleanupFailures) != 0 {
				t.Fatalf("result=%+v released=%v", result, revisions.released)
			}
			var cleanupRec diagnostics.Record
			for _, rec := range drainTestDiagnostics(stream) {
				if rec.Payload().Get("stage").Text() == TransferRevisionCleanupSettled.DiagnosticName() {
					cleanupRec = rec
				}
			}
			if !cleanupRec.Valid() || cleanupRec.Payload().Get("failed").Bool() ||
				cleanupRec.Payload().Get("file_id").Text() != diagnostics.Identity(file.Bytes()).Text() {
				t.Fatalf("cleanup trace=%+v", cleanupRec)
			}
		})
	})

	t.Run("output admission failure keeps release live until outer caller cancels", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			releaseEntered := make(chan struct{})
			var initialReleaseErr error
			admitErr := outputFailure(fault.ScopeOutputPause, fault.OutputStateIO, errors.New("disk full"))
			job, revisions, file, handle := newDiscoveryFailureJob(
				t, 0xb0,
				nil,
				admitErr,
				func(releaseCtx context.Context, _ RevisionHandle) error {
					initialReleaseErr = releaseCtx.Err()
					close(releaseEntered)
					<-releaseCtx.Done()
					return releaseCtx.Err()
				},
			)

			done := make(chan JobResult, 1)
			go func() { done <- job.Run(ctx) }()
			<-releaseEntered
			started := time.Now()
			cancel()
			result := <-done
			if elapsed := time.Since(started); elapsed >= time.Second {
				t.Fatalf("caller cancel mid-release stalled for %v", elapsed)
			}
			if initialReleaseErr != nil {
				t.Fatalf("release ctx started canceled before caller cancel: %v", initialReleaseErr)
			}
			if result.Outcome != DirectTreeOutcomePaused ||
				result.TerminationFault != mustOutputFault(fault.ScopeOutputPause, fault.OutputStateIO) ||
				len(revisions.released) != 1 || revisions.released[0] != handle ||
				len(result.RevisionCleanupFailures) != 1 ||
				result.RevisionCleanupFailures[0].FileID != file ||
				result.RevisionCleanupFailures[0].Interruption != TransferInterruptionCanceled {
				t.Fatalf("result=%+v released=%v", result, revisions.released)
			}
		})
	})

	t.Run("dead session reports transport cleanup fault instead of fabricated caller cancellation", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var releaseCtxErr error
			transportErr := sessionTransportFailure(errors.New("session closed"))
			job, revisions, file, handle := newDiscoveryFailureJob(
				t, 0xc0,
				transportErr,
				nil,
				func(releaseCtx context.Context, _ RevisionHandle) error {
					releaseCtxErr = releaseCtx.Err()
					return sessionTransportFailure(errors.New("runtime closed"))
				},
			)

			result := job.Run(context.Background())
			if releaseCtxErr != nil {
				t.Fatalf("release ctx err=%v, want nil (session failure should come from client)", releaseCtxErr)
			}
			wantFault := mustSessionFault(fault.ScopeSessionTerminal, fault.SessionTransport)
			if result.Outcome != DirectTreeOutcomePaused || result.TerminationFault != wantFault ||
				len(revisions.released) != 1 || revisions.released[0] != handle ||
				len(result.RevisionCleanupFailures) != 1 ||
				result.RevisionCleanupFailures[0].FileID != file ||
				result.RevisionCleanupFailures[0].Fault != wantFault ||
				result.RevisionCleanupFailures[0].Interruption != 0 {
				t.Fatalf("result=%+v released=%v", result, revisions.released)
			}
		})
	})
}

// multiFileJob shares count files of one chunk each directly under the root.
func multiFileJob(t *testing.T, output *jobOutput, revisions *jobRevisionClient, count int) (*TransferJob, []catalog.FileID) {
	t.Helper()
	share := output.share
	root := transferID[catalog.DirectoryID](131)
	size := uint64(catalog.MinChunkSize)
	revisions.opened = make(map[catalog.FileID]OpenedRevision)
	revisions.failures = make(map[catalog.FileID]error)
	files := make([]catalog.FileID, 0, count)
	entries := make([]catalog.Entry, 0, count)
	for index := range count {
		file := transferID[catalog.FileID](byte(140 + index))
		files = append(files, file)
		entries = append(entries, jobEntry(t, file, fmt.Sprintf("file-%d.bin", index), size))
		descriptor := jobDescriptor(t, share, file, byte(160+index), size)
		revisions.opened[file], _ = NewOpenedRevision(transferID[RevisionHandle](byte(180+index)), descriptor)
	}
	snapshot := jobSnapshot(t, share, root, 132, entries...)
	rules, _ := NewSelectionRules(true, nil)
	job, err := newTestTransferJob(t, testTransferJobConfig{
		ShareInstance: share, SyntheticRoot: root, Rules: rules,
		Catalog:   failingCatalog{snapshots: map[catalog.DirectoryID]catalog.DirectorySnapshot{root: snapshot}, failures: make(map[catalog.DirectoryID]error)},
		Revisions: revisions, Blocks: scriptedRangeReader{}, Materializer: output,
	})
	if err != nil {
		t.Fatal(err)
	}
	return job, files
}

func TestOneSlowReleaseDoesNotBlockHealthySiblings(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		output := newJobOutput(transferID[catalog.ShareInstance](95))
		revisions := &jobRevisionClient{}
		const fileCount = revisionwait.MaxBackgroundReleases + 3
		job, files := multiFileJob(t, output, revisions, fileCount)
		job.settlementTimeout = time.Second
		lastOpened := make(chan struct{})
		var openOnce sync.Once
		revisions.openHook = func() {
			revisions.mu.Lock()
			opens := len(revisions.order)
			revisions.mu.Unlock()
			if opens == fileCount {
				openOnce.Do(func() { close(lastOpened) })
			}
		}
		lastReleaseErr := errors.New("sender did not confirm the last release")
		job.revisions = blockingReleaseRevisionClient{
			jobRevisionClient: revisions,
			onRelease: func(releaseCtx context.Context, handle RevisionHandle) error {
				if handle == revisions.opened[files[fileCount-1]].Handle {
					return lastReleaseErr
				}
				if handle != revisions.opened[files[0]].Handle {
					return nil
				}
				// Later successes should keep freeing slots while the first RPC stalls.
				select {
				case <-lastOpened:
					return nil
				case <-releaseCtx.Done():
					return releaseCtx.Err()
				}
			},
		}

		started := time.Now()
		result := job.Run(context.Background())
		if elapsed := time.Since(started); elapsed >= time.Second {
			t.Fatalf("last file waited %v for the previous release", elapsed)
		}
		if result.Outcome != DirectTreeOutcomeSuccess || result.SucceededFiles != fileCount || len(result.Files) != 0 {
			t.Fatalf("result=%+v", result)
		}
		if len(revisions.released) != fileCount {
			t.Fatalf("released=%v", revisions.released)
		}
		// Background releases are joined before the result, so a failed one is
		// still reported for the file that owned it.
		if len(result.RevisionCleanupFailures) != 1 || result.RevisionCleanupFailures[0].FileID != files[fileCount-1] ||
			!errors.Is(result.RevisionCleanupFailures[0].Cause, lastReleaseErr) {
			t.Fatalf("cleanup failures=%+v", result.RevisionCleanupFailures)
		}
	})
}

func TestAcceptedFileReleasesStayBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		output := newJobOutput(transferID[catalog.ShareInstance](96))
		revisions := &jobRevisionClient{}
		const fileCount = revisionwait.MaxBackgroundReleases + 3
		job, _ := multiFileJob(t, output, revisions, fileCount)
		job.settlementTimeout = time.Second
		var mu sync.Mutex
		pending, peak := 0, 0
		job.revisions = blockingReleaseRevisionClient{
			jobRevisionClient: revisions,
			onRelease: func(releaseCtx context.Context, _ RevisionHandle) error {
				mu.Lock()
				pending++
				peak = max(peak, pending)
				mu.Unlock()
				<-releaseCtx.Done()
				mu.Lock()
				pending--
				mu.Unlock()
				return releaseCtx.Err()
			},
		}

		result := job.Run(context.Background())
		if result.Outcome != DirectTreeOutcomeSuccess || result.SucceededFiles != fileCount {
			t.Fatalf("result=%+v", result)
		}
		if peak != revisionwait.MaxBackgroundReleases {
			t.Fatalf("peak pending releases=%d, want %d", peak, revisionwait.MaxBackgroundReleases)
		}
		if len(revisions.released) != fileCount || len(result.RevisionCleanupFailures) != fileCount {
			t.Fatalf("released=%d cleanup failures=%d", len(revisions.released), len(result.RevisionCleanupFailures))
		}
	})
}

func TestRevisionCleanupFailuresKeepFileOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		output := newJobOutput(transferID[catalog.ShareInstance](97))
		revisions := &jobRevisionClient{}
		const fileCount = 3
		job, files := multiFileJob(t, output, revisions, fileCount)
		job.settlementTimeout = time.Second
		releaseErr := errors.New("sender did not confirm the release")
		lastReleased := make(chan struct{})
		job.revisions = blockingReleaseRevisionClient{
			jobRevisionClient: revisions,
			onRelease: func(releaseCtx context.Context, handle RevisionHandle) error {
				if handle == revisions.opened[files[0]].Handle {
					// The first file's release settles only after the last one's.
					select {
					case <-lastReleased:
					case <-releaseCtx.Done():
					}
				}
				if handle == revisions.opened[files[fileCount-1]].Handle {
					close(lastReleased)
				}
				return releaseErr
			},
		}

		result := job.Run(context.Background())
		if result.Outcome != DirectTreeOutcomeSuccess || len(result.RevisionCleanupFailures) != fileCount {
			t.Fatalf("result=%+v cleanup=%+v", result, result.RevisionCleanupFailures)
		}
		for index, failure := range result.RevisionCleanupFailures {
			if failure.FileID != files[index] {
				t.Fatalf("cleanup failure %d belongs to %v, want %v", index, failure.FileID, files[index])
			}
		}
	})
}

type singleSlotRevisions struct {
	*jobRevisionClient
	busy         *revisionwait.CapacitySignal
	held         atomic.Bool
	releaseDelay time.Duration
}

func (c *singleSlotRevisions) OpenRevision(ctx context.Context, file catalog.FileID) (OpenedRevision, error) {
	if !c.held.CompareAndSwap(false, true) {
		return OpenedRevision{}, c.busy
	}
	return c.jobRevisionClient.OpenRevision(ctx, file)
}

func (c *singleSlotRevisions) ReleaseRevision(ctx context.Context, handle RevisionHandle) error {
	time.Sleep(c.releaseDelay)
	c.held.Store(false)
	return c.jobRevisionClient.ReleaseRevision(ctx, handle)
}

func singleSlotJob(t *testing.T, files int, releaseDelay, budget time.Duration) (*TransferJob, *singleSlotRevisions) {
	t.Helper()
	client := &singleSlotRevisions{
		jobRevisionClient: &jobRevisionClient{},
		busy:              capacityJobSignal(t, content.DefaultCapacityRetryAfter), releaseDelay: releaseDelay,
	}
	job, _ := multiFileJob(t, newJobOutput(transferID[catalog.ShareInstance](98)), client.jobRevisionClient, files)
	job.revisions = client
	session := client.busy.ProtocolSession()
	job.session = fixedJobSession(session)
	wait, err := revisionwait.NewWaiter(revisionwait.Config{
		WaitBudget: budget, WatchSession: revisionwait.WatchLifetime(session, t.Context()),
		Jitter: func(time.Duration) (time.Duration, error) { return 0, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	job.revisionWait = wait
	return job, client
}

func TestSingleSlotSenderOnlyChargesOneCapacityWait(t *testing.T) {
	const hint = content.DefaultCapacityRetryAfter
	for _, delay := range []time.Duration{hint / 2, hint + hint/2} {
		t.Run(delay.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const files = 8
				job, client := singleSlotJob(t, files, delay, revisionwait.DefaultWaitBudget)
				result := job.Run(context.Background())
				if result.Outcome != DirectTreeOutcomeSuccess || result.SucceededFiles != files ||
					len(client.released) != files || client.held.Load() {
					t.Fatalf("published=%d released=%d cause=%v", result.SucceededFiles, len(client.released), result.TerminationCause)
				}
				if got := result.Progress.CapacityWait; got.Attempts != 1 || got.AccumulatedWait != max(delay, hint) {
					t.Fatalf("capacity wait=%+v, want one retry after backoff and release", got)
				}
			})
		})
	}
}

func TestSingleSlotSenderPreservesCallerDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const delay = 40 * time.Millisecond
		job, client := singleSlotJob(t, 2, delay, revisionwait.DefaultWaitBudget)
		ctx, cancel := context.WithTimeout(t.Context(), content.DefaultCapacityRetryAfter)
		defer cancel()
		start := time.Now()
		result := job.Run(ctx)
		if result.Outcome != DirectTreeOutcomeSuccess || result.SucceededFiles != 2 ||
			result.Progress.CapacityWait.Attempts != 0 || client.held.Load() || time.Since(start) != 2*delay {
			t.Fatalf("published=%d wait=%+v elapsed=%v cause=%v", result.SucceededFiles, result.Progress.CapacityWait, time.Since(start), result.TerminationCause)
		}
	})
}

func TestSingleSlotSenderPreservesLastCapacityRetry(t *testing.T) {
	const hint = content.DefaultCapacityRetryAfter
	for _, budget := range []time.Duration{2 * hint, revisionwait.DefaultWaitBudget} {
		t.Run(budget.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const files = 3
				job, client := singleSlotJob(t, files, 20*time.Millisecond, budget)
				// Another receiver leaves just one hint in the shared wait budget.
				// Our own leases must not force a pause once the slot is available.
				client.held.Store(true)
				priorWait := budget - hint
				time.AfterFunc(priorWait-hint/2, func() { client.held.Store(false) })
				result := job.Run(t.Context())
				if result.Outcome != DirectTreeOutcomeSuccess || result.SucceededFiles != files ||
					len(client.released) != files || client.held.Load() {
					t.Fatalf("published=%d released=%d cause=%v", result.SucceededFiles, len(client.released), result.TerminationCause)
				}
				if got := result.Progress.CapacityWait; got.AccumulatedWait != priorWait || got.ActiveWaiters != 0 {
					t.Fatalf("capacity wait=%+v, want only the initial %v", got, priorWait)
				}
			})
		})
	}
}

func TestReleasePressureBelongsToOverlappingSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		first := transferID[protocolsession.ProtocolSessionID](10)
		next := transferID[protocolsession.ProtocolSessionID](11)
		session := &changingJobSession{id: first}
		const delay = 10 * time.Millisecond
		run := immediateSettlementJobRun(transferID[catalog.ShareInstance](99), blockingReleaseRevisionClient{
			jobRevisionClient: &jobRevisionClient{},
			onRelease:         func(context.Context, RevisionHandle) error { time.Sleep(delay); return nil },
		})
		run.job.session = session
		ctx := context.Background()
		plan := plannedFile{file: transferID[catalog.FileID](12)}
		signal := capacitySignalForSession(t, first, delay)
		run.constrainRevisionReleases(plan, first, signal)
		start := time.Now()
		run.releaseAfterSettlement(ctx, plan, transferID[RevisionHandle](13))
		if time.Since(start) != 0 {
			t.Fatal("a denial without outstanding cleanup disabled overlap")
		}
		run.constrainRevisionReleases(plan, first, signal)
		run.releaseAfterSettlement(ctx, plan, transferID[RevisionHandle](14))
		if elapsed := time.Since(start); elapsed != 2*delay {
			t.Fatalf("serial releases took %v", elapsed)
		}
		session.set(next)
		start = time.Now()
		run.releaseAfterSettlement(ctx, plan, transferID[RevisionHandle](15))
		run.constrainRevisionReleases(plan, first, signal)
		if time.Since(start) != 0 {
			t.Fatal("replacement session inherited old release pressure")
		}
		run.drainRevisionReleases()
	})
}

func TestOldHandleCannotThrottleReplacementSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		first := transferID[protocolsession.ProtocolSessionID](10)
		next := transferID[protocolsession.ProtocolSessionID](11)
		oldHandle := transferID[RevisionHandle](12)
		newHandle := transferID[RevisionHandle](13)
		const delay = 10 * time.Millisecond
		run := immediateSettlementJobRun(transferID[catalog.ShareInstance](99), blockingReleaseRevisionClient{
			jobRevisionClient: &jobRevisionClient{},
			onRelease: func(_ context.Context, handle RevisionHandle) error {
				if handle == oldHandle {
					time.Sleep(5 * delay)
				} else {
					time.Sleep(delay)
				}
				return nil
			},
		})
		// Discovery has reconnected between the final read and output commit.
		run.job.session = &changingJobSession{
			id: next, owners: map[RevisionHandle]protocolsession.ProtocolSessionID{oldHandle: first},
		}
		wait, err := revisionwait.NewWaiter(revisionwait.Config{
			WaitBudget: delay, WatchSession: revisionwait.WatchLifetime(next, t.Context()),
		})
		if err != nil {
			t.Fatal(err)
		}
		run.job.revisionWait = wait
		stream := newTestDiagnosticsStream(t)
		run.job.diagnostics = stream.Sink()
		plan := plannedFile{file: transferID[catalog.FileID](14)}
		signal := capacitySignalForSession(t, next, delay)
		start := time.Now()
		run.releaseAfterSettlement(t.Context(), plan, oldHandle)
		before, err := run.prepareRevisionOpen(t.Context(), plan)
		if err != nil {
			t.Fatal(err)
		}
		run.constrainRevisionReleases(plan, before, signal)
		run.releaseAfterSettlement(t.Context(), plannedFile{file: transferID[catalog.FileID](15)}, newHandle)
		if time.Since(start) != 0 {
			t.Fatal("an old lease triggered serial cleanup on the replacement")
		}
		run.constrainRevisionReleases(plan, next, signal)
		if time.Since(start) != delay {
			t.Fatal("replacement pressure must wait only for the replacement lease")
		}
		run.releaseAfterSettlement(t.Context(), plannedFile{file: transferID[catalog.FileID](16)}, transferID[RevisionHandle](17))
		if time.Since(start) != 2*delay {
			t.Fatal("replacement pressure did not serialize the next release")
		}
		run.drainRevisionReleases()
		for _, rec := range drainTestDiagnostics(stream) {
			if rec.Payload().Get("stage").Text() == TransferRevisionCleanupSettled.DiagnosticName() &&
				rec.Payload().Get("file_id").Text() == diagnostics.Identity(plan.file.Bytes()).Text() {
				if got := rec.Correlation().Get("protocol_session_id").Text(); got != diagnostics.Identity(first[:]).Text() {
					t.Fatalf("old lease attributed to %q", got)
				}
				return
			}
		}
		t.Fatal("missing cleanup diagnostic for old lease")
	})
}

func TestCleanupBudgetPrefersEarlierReleasesAndUnfinishedItems(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		first := transferID[RevisionHandle](1)
		run := immediateSettlementJobRun(transferID[catalog.ShareInstance](100), blockingReleaseRevisionClient{
			jobRevisionClient: &jobRevisionClient{},
			onRelease: func(_ context.Context, h RevisionHandle) error {
				if h == first {
					time.Sleep(time.Millisecond)
				}
				return errors.New("unconfirmed")
			},
		})
		for range MaximumRetainedJobFailures - 1 {
			run.recordDirectoryFailure(DirectoryJobFailure{Path: "dir"})
		}
		for i, name := range []string{"a.bin", "b.bin"} {
			path, err := ordinaryoutput.NewArtifactPath(name)
			if err != nil {
				t.Fatal(err)
			}
			run.releaseAfterSettlement(context.Background(), plannedFile{artifactPath: path}, transferID[RevisionHandle](byte(i+1)))
		}
		run.drainRevisionReleases()
		if len(run.revisionCleanupFailures) != 1 || run.revisionCleanupFailures[0].Path != "a.bin" || run.omittedRevisionCleanupFailures != 1 {
			t.Fatalf("retained=%v omitted=%d", run.revisionCleanupFailures, run.omittedRevisionCleanupFailures)
		}
		run.recordFileFailure(FileJobFailure{Path: "unfinished"})
		if len(run.files) != 1 || len(run.revisionCleanupFailures) != 0 || run.omittedRevisionCleanupFailures != 2 {
			t.Fatalf("files=%v retained=%v omitted=%d", run.files, run.revisionCleanupFailures, run.omittedRevisionCleanupFailures)
		}
	})
}

func TestItemFailureReclaimsCleanupPathBytesFromTail(t *testing.T) {
	run := &jobRun{}
	for _, path := range []string{"a", "bb", "ccc"} {
		run.recordRevisionCleanupFailure(RevisionCleanupFailure{Path: path})
	}
	run.recordDirectoryFailure(DirectoryJobFailure{Path: strings.Repeat("d", int(MaximumRetainedFailurePathBytes)-1)})
	run.recordRevisionCleanupFailure(RevisionCleanupFailure{Path: "z"})
	if len(run.directories) != 1 || len(run.revisionCleanupFailures) != 1 ||
		run.revisionCleanupFailures[0].Path != "a" || run.omittedRevisionCleanupFailures != 3 {
		t.Fatalf("retained=%v omitted=%d", run.revisionCleanupFailures, run.omittedRevisionCleanupFailures)
	}
}
