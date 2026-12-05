package transfer

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/content"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/transfer/fault"
)

type interruptedReplayCatalog struct {
	CatalogReader
	ready         chan struct{}
	interruptOpen bool
	targetOpen    int
	blockPage     int
	opens         int
}

func (source *interruptedReplayCatalog) OpenDirectoryPages(
	ctx context.Context,
	directory catalog.DirectoryID,
	mode catalog.PageReadMode,
) (catalog.DirectoryPageCursor, error) {
	source.opens++
	if source.opens != source.targetOpen {
		return source.CatalogReader.OpenDirectoryPages(ctx, directory, mode)
	}
	if source.interruptOpen {
		close(source.ready)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	cursor, err := source.CatalogReader.OpenDirectoryPages(ctx, directory, mode)
	if err != nil {
		return nil, err
	}
	return &interruptedReplayCursor{
		DirectoryPageCursor: cursor, ready: source.ready, blockPage: source.blockPage,
	}, nil
}

type interruptedReplayCursor struct {
	catalog.DirectoryPageCursor
	ready     chan struct{}
	blockPage int
	nextCalls int
}

func (cursor *interruptedReplayCursor) Next(ctx context.Context) (catalog.CatalogPage, bool, error) {
	if cursor.nextCalls == cursor.blockPage {
		close(cursor.ready)
		<-ctx.Done()
		return catalog.CatalogPage{}, false, ctx.Err()
	}
	cursor.nextCalls++
	return cursor.DirectoryPageCursor.Next(ctx)
}

type replayGatedRangeReader struct {
	RangeReader
	ready <-chan struct{}
}

func (reader replayGatedRangeReader) ReadRange(
	ctx context.Context,
	handle RevisionHandle,
	descriptor content.FileRevisionDescriptor,
	requested content.Range,
	sink RangeSink,
) error {
	select {
	case <-reader.ready:
		return reader.RangeReader.ReadRange(ctx, handle, descriptor, requested, sink)
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestTransferJobPreservesWorkerStopDuringCatalogReplay(t *testing.T) {
	for _, test := range []struct {
		name              string
		interruptOpen     bool
		withChild         bool
		targetOpen        int
		blockPage         int
		wantDiscovery     DiscoveryStatus
		wantDiscoveryFail bool
	}{
		{
			// Leaf multi-page root with streaming replay: page 0 enqueues
			// file.bin, then page 1 blocks in cursor.Next while the worker
			// fails. Authenticated leaf discovery remains complete.
			name:          "next",
			targetOpen:    2,
			blockPage:     1,
			wantDiscovery: DiscoveryComplete,
		},
		{
			// Multi-page root with a subdirectory and streaming replay: file
			// replay (open #2) enqueues file.bin, then directory replay
			// (open #3) blocks in OpenDirectoryPages while the worker fails.
			name:              "open",
			interruptOpen:     true,
			withChild:         true,
			targetOpen:        3,
			wantDiscovery:     DiscoveryFailed,
			wantDiscoveryFail: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			share := transferID[catalog.ShareInstance](0x91)
			root := transferID[catalog.DirectoryID](0x92)
			file := transferID[catalog.FileID](0x93)
			other := transferID[catalog.FileID](0x94)
			child := transferID[catalog.DirectoryID](0x96)
			descriptor := jobDescriptor(t, share, file, 1, 1)
			opened, err := NewOpenedRevision(transferID[RevisionHandle](0x95), descriptor)
			if err != nil {
				t.Fatal(err)
			}
			rules, err := NewPathSelectionRules([]string{"file.bin"})
			if err != nil {
				t.Fatal(err)
			}
			snapshots := map[catalog.DirectoryID]catalog.DirectorySnapshot{
				root: multiPageJobSnapshot(
					t, share, root, 1,
					jobEntry(t, file, "file.bin", 1),
					jobEntry(t, other, "other.bin", 1),
				),
			}
			if test.withChild {
				rules, err = NewSelectionRules(true, nil)
				if err != nil {
					t.Fatal(err)
				}
				snapshots[root] = multiPageJobSnapshot(
					t, share, root, 1,
					jobEntry(t, file, "file.bin", 1),
					jobDirectoryEntry(t, child, "sub"),
				)
				snapshots[child] = jobSnapshot(t, share, child, 2)
			}
			output := newJobOutput(share)
			output.transactionScript.commitErr = outputFailure(
				fault.ScopeFileLocal, fault.OutputStateIO, errors.New("publication authority was lost"),
			)
			ready := make(chan struct{})
			baseCatalog := failingCatalog{
				snapshots: snapshots,
				failures:  make(map[catalog.DirectoryID]error),
			}
			job, err := newTestTransferJob(t, testTransferJobConfig{
				ShareInstance: share, SyntheticRoot: root, Rules: rules,
				MultiPageReplayCacheBytes: new(uint64(0)),
				Catalog: &interruptedReplayCatalog{
					CatalogReader: baseCatalog, ready: ready,
					interruptOpen: test.interruptOpen,
					targetOpen:    test.targetOpen,
					blockPage:     test.blockPage,
				},
				Revisions: &jobRevisionClient{
					opened: map[catalog.FileID]OpenedRevision{file: opened}, failures: make(map[catalog.FileID]error),
				},
				Blocks: replayGatedRangeReader{
					RangeReader: scriptedRangeReader{}, ready: ready,
				},
				Materializer: output,
			})
			if err != nil {
				t.Fatal(err)
			}
			stream := newTestDiagnosticsStream(t)
			job.diagnostics = stream.Sink()
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()

			result := job.Run(ctx)
			expected := mustOutputFault(fault.ScopeFileLocal, fault.OutputStateIO)
			if result.Outcome != DirectTreeOutcomePaused || result.TerminationFault != expected ||
				result.SettlementFault != expected || result.TerminationInterruption.Valid() {
				t.Fatalf("worker stop outcome=%v termination=%v settlement=%v interruption=%v",
					result.Outcome, result.TerminationFault, result.SettlementFault, result.TerminationInterruption)
			}
			var discoveryRec diagnostics.Record
			for _, rec := range drainTestDiagnostics(stream) {
				if rec.Payload().Get("stage").Text() == TransferDiscoveryCompleted.DiagnosticName() {
					discoveryRec = rec
				}
			}
			if result.Progress.Discovery != test.wantDiscovery || !discoveryRec.Valid() ||
				discoveryRec.Payload().Get("discovery").Text() != test.wantDiscovery.DiagnosticName() ||
				discoveryRec.Payload().Get("failed").Bool() != test.wantDiscoveryFail ||
				discoveryRec.Payload().Get("fault").Present() != test.wantDiscoveryFail {
				t.Fatalf("authenticated discovery status=%v rec=%+v", result.Progress.Discovery, discoveryRec)
			}
			transaction := output.transactions["windshare/file.bin"]
			if transaction == nil || transaction.commitCalls != 1 || transaction.pauseCalls != 0 ||
				transaction.retireCalls != 0 || output.pauseCalls != 1 || output.completeCalls != 0 {
				t.Fatalf("worker settlement was repeated: transaction=%+v pause=%d complete=%d",
					transaction, output.pauseCalls, output.completeCalls)
			}
		})
	}
}

func TestDiscoveryIsolationPreservesOnlyThePropagatedWorkerCause(t *testing.T) {
	for _, phase := range []string{"initial", "replay"} {
		for _, propagated := range []bool{true, false} {
			name := "independent fault"
			if propagated {
				name = "worker cause"
			}
			t.Run(phase+"/"+name, func(t *testing.T) {
				root := transferID[catalog.DirectoryID](0x92)
				run := &jobRun{job: &TransferJob{root: root}}
				workerCause := fault.New(
					mustOutputFault(fault.ScopeFileLocal, fault.OutputStateIO), errors.New("worker stopped"),
				)
				ctx, cancel := context.WithCancelCause(t.Context())
				cancel(workerCause)
				failure := normalizeCatalogBoundary(ctx, context.Canceled)
				if !propagated {
					// Matching fault values do not prove that an independent catalog
					// failure was caused by the worker's cancellation.
					failure = fault.New(workerCause.Fault(), errors.New("independent catalog failure"))
				}
				var got error
				if phase == "initial" {
					var checkpoint nodeLedgerCheckpoint
					got = run.isolateIncrementalFailure(ctx, checkpoint, root, "", failure)
				} else {
					discovery := incrementalDirectoryDiscovery{
						run: run, request: incrementalDirectoryRequest{directory: root},
					}
					got = discovery.handleReplayFailure(ctx, failure)
				}
				if propagated {
					if got != workerCause {
						t.Fatalf("worker cause was reclassified: %v", got)
					}
				} else if expected := mustCatalogFault(fault.ScopeSessionTerminal, fault.CatalogInvalidGeneration); fault.FaultOf(got) != expected {
					t.Fatalf("independent root failure was suppressed: got=%v want=%v", fault.FaultOf(got), expected)
				}
			})
		}
	}
}
