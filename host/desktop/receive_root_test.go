package desktop

import (
	"context"
	"errors"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/windshare/windshare/adapters/filesystem"
	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/recovery"
)

func TestReceiveConflictKeepsOriginalDestination(t *testing.T) {
	for _, during := range []bool{false, true} {
		name := "before settlement"
		if during {
			name = "during inventory"
		}
		t.Run(name, func(t *testing.T) {
			original, current := t.TempDir(), t.TempDir()
			id := receivecontract.OperationID{1}
			share := catalog.ShareInstance{2}
			block := recovery.BlockedItem{PathKnown: true, ArtifactPath: "photos/file.bin", Reason: recovery.BlockedRevisionConflict,
				ReviewTarget: receivecontract.ReviewTarget{Kind: receivecontract.ReviewTemporaryFile, Path: ".windshare-tmp/" + encodeIdentity(id[:]) + "/file.part"}, RestartID: strings.Repeat("ac", 32)}
			const saved = 87 << 30
			op := recovery.Operation{ID: id, State: recovery.OperationResumable, BlockedItems: []recovery.BlockedItem{block},
				Retained: &recovery.RetainedMetadata{EntryKind: recovery.OperationKindDirectory, StagedBytes: saved, ShareInstance: share}}
			other := recovery.Operation{ID: receivecontract.OperationID{3}, State: recovery.OperationIncomplete}
			release := make(chan struct{})
			var resumed engine.ReceiveRequest
			lookups := 0
			app := newApplication("switch", dependencies{
				log: func(string, any) {}, close: func(context.Context) error { return nil },
				startReceive: func(_ context.Context, req engine.ReceiveRequest, _ receiveSessionHandle) (receiveTaskHandle, error) {
					resumed = req
					return nil, errors.New("stop before network")
				},
				lookupRetainedReceive: func(_ context.Context, root string, target receivecontract.OperationID) (*recovery.Operation, error) {
					lookups++
					if root != original || target != id {
						t.Errorf("unexpected lookup: %q %x", root, target)
					}
					return &op, nil
				},
				listRetainedReceives: func(ctx context.Context, root string) (recovery.Snapshot, error) {
					if root == current {
						return recovery.Snapshot{Operations: []recovery.Operation{other}}, nil
					}
					if root != original || !during {
						t.Errorf("unexpected directory scan: %q", root)
						return recovery.Snapshot{}, nil
					}
					select {
					case <-release:
					case <-ctx.Done():
						return recovery.Snapshot{}, ctx.Err()
					}
					return recovery.Snapshot{Operations: []recovery.Operation{op}}, nil
				},
			})
			t.Cleanup(func() { _ = app.close() })
			changeDefault := func() {
				t.Helper()
				msg := app.execute(Request{ID: "switch", Command: "receive_refresh_retained", Receive: &ReceiveInput{Destination: current}})
				if msg.Error != nil {
					t.Fatal(msg.Error)
				}
			}
			task := newFakeReceiveTask("download", original)
			tr := &receiveTransferRecord{id: "live", shareInstance: share, destinationRoot: original, state: ReceiveTransferDownloading, task: task}
			app.mu.Lock()
			app.discoveryRoot = original
			app.receives[tr.id] = tr
			app.mu.Unlock()
			if !during {
				changeDefault()
				app.work.Wait()
			}
			task.finish(engine.TaskResult[engine.ReceiveResult]{Outcome: engine.OutcomePartial, Value: engine.ReceiveResult{
				Operation: id, ShareInstance: share, Recovery: engine.ReceiveRecoveryOutcome{Retention: engine.ReceiveRetentionCheckpoints, Reason: engine.ReceiveRecoveryCheckpointRevisionConflict},
				ItemFailures: engine.ReceiveItemFailures{Files: []engine.ReceiveFileFailure{
					{Path: block.ArtifactPath, Kind: engine.ReceiveFileFailureItemBlocked, ItemBlock: transfer.ItemBlockRevisionConflict},
					{Path: "offline", Kind: engine.ReceiveFileFailureSourceUnavailable},
				}},
			}})
			// Snapshot settles the task synchronously. The inventory cannot publish until after the switch.
			app.snapshot()
			if during {
				changeDefault()
				close(release)
			}
			app.work.Wait()
			rows := app.snapshot().Receives
			if len(rows) != 2 {
				t.Fatalf("wrong history: %+v", rows)
			}
			row, history := rows[0], rows[1]
			if row.OperationID != tr.id {
				row, history = history, row
			}
			want := ReceiveItemFailureView{Path: block.ArtifactPath, Kind: block.Reason.String(), ReviewTarget: block.ReviewTarget, RestartID: block.RestartID}
			if row.OperationID != tr.id || history.OperationID != retainedViewID(current, other.ID) || row.DestinationRoot != original || !row.CanResume || row.RestartReusableBytes != saved ||
				len(row.ItemFailures) != 2 || row.ItemFailures[0] != want || row.ItemFailures[1].Path != "offline" {
				t.Fatalf("lost original recovery or current history: %+v", rows)
			}
			if msg := app.execute(Request{ID: "file", Command: "receive_resume", OperationID: row.OperationID, RestartCheckpoint: block.RestartID}); msg.Error != nil {
				t.Fatal(msg.Error)
			}
			app.work.Wait()
			wantLookups := 2
			if during {
				// The initial directory scan already covered settlement.
				wantLookups = 1
			}
			if lookups != wantLookups {
				t.Fatalf("got %d original-directory lookups, want %d", lookups, wantLookups)
			}
			output, ok := resumed.Output.(filesystem.FilesystemOutput)
			if !ok || resumed.OperationID != id || resumed.Admission != engine.ReceiveResumeExisting || resumed.Destination != original || output.RootPath != original || output.RestartCheckpoint != block.RestartID {
				t.Fatalf("wrong file restart: %+v", resumed)
			}
		})
	}
}

func TestReceiveRecoveryLookupRejectsLateResults(t *testing.T) {
	const saved = 50 << 30
	id := receivecontract.OperationID{4}
	for _, reason := range []string{"newer inventory", "new attempt", "replaced task", "released operation"} {
		t.Run(reason, func(t *testing.T) {
			root := t.TempDir()
			release := make(chan struct{})
			started := make(chan struct{})
			app := newApplication("late", dependencies{
				log: func(string, any) {}, close: func(context.Context) error { return nil },
				lookupRetainedReceive: func(ctx context.Context, _ string, _ receivecontract.OperationID) (*recovery.Operation, error) {
					select {
					case <-started:
						// Only the post-rejection lookup sees the current checkpoint.
						return &recovery.Operation{ID: id, State: recovery.OperationResumable, Retained: &recovery.RetainedMetadata{StagedBytes: saved}}, nil
					default:
						close(started)
					}
					select {
					case <-release:
					case <-ctx.Done():
						return nil, ctx.Err()
					}
					return &recovery.Operation{ID: id, State: recovery.OperationIncomplete, Retained: &recovery.RetainedMetadata{}}, nil
				},
				startReceive: func(context.Context, engine.ReceiveRequest, receiveSessionHandle) (receiveTaskHandle, error) {
					return nil, errors.New("admission failed")
				},
			})
			t.Cleanup(func() { _ = app.close() })
			tr := &receiveTransferRecord{id: "live", state: ReceiveTransferPaused, destinationRoot: root, receiveOpID: id,
				canRetry: true, retention: engine.ReceiveRetentionCheckpoints,
				receiveProgress: receiveProgress{completedBytes: saved, restartReusableBytes: saved, checkpoint: checkpointPresent}}
			app.mu.Lock()
			app.discoveryRoot = t.TempDir()
			app.receives[tr.id] = tr
			app.reconcileRetainedOperationsLocked(root, id)
			switch reason {
			case "newer inventory":
				app.applyRetainedSnapshotLocked(root, recovery.Snapshot{Operations: []recovery.Operation{{
					ID: id, State: recovery.OperationResumable, Retained: &recovery.RetainedMetadata{StagedBytes: saved},
				}}})
			case "new attempt":
				<-started
				app.launchReceiveTransferLocked(tr, tr.resumeRequest(""), nil)
			case "replaced task":
				replacement := *tr
				app.receives[tr.id] = &replacement
			case "released operation":
				tr.receiveOpID = receivecontract.OperationID{}
			}
			app.mu.Unlock()
			if reason == "new attempt" {
				waitSnapshotCondition(t, app, func(s Snapshot) bool {
					return s.Receives[0].State == ReceiveTransferFailed && s.Receives[0].PendingResumeBytes == saved
				})
			}
			close(release)
			app.work.Wait()
			row := app.snapshot().Receives[0]
			if row.displayBytes() != saved || row.CheckpointProgress != checkpointPresent || sumReceiveBytes(tr.completedBytes, tr.pendingResumeBytes) != saved {
				t.Fatalf("late read changed saved progress: %+v", row)
			}
		})
	}
}

func TestReceiveRecoveryLookupIsScopedAndPreservesUncertainProgress(t *testing.T) {
	const saved = 1024
	root := t.TempDir()
	id := receivecontract.OperationID{5}
	for _, tc := range []struct {
		name string
		op   *recovery.Operation
		err  error
	}{
		{"missing", nil, nil},
		{"offline", nil, errors.New("offline")},
		{"busy", &recovery.Operation{ID: id, Running: true, State: recovery.OperationIncomplete}, nil},
		{"wrong operation", &recovery.Operation{ID: receivecontract.OperationID{6}, State: recovery.OperationIncomplete, Retained: &recovery.RetainedMetadata{}}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			app := newApplication("scope", dependencies{
				log: func(string, any) {}, close: func(context.Context) error { return nil },
				lookupRetainedReceive: func(_ context.Context, dir string, target receivecontract.OperationID) (*recovery.Operation, error) {
					if dir != root || target != id {
						t.Errorf("unexpected lookup: %q %x", dir, target)
						return nil, nil
					}
					calls++
					return tc.op, tc.err
				},
			})
			t.Cleanup(func() { _ = app.close() })
			app.mu.Lock()
			for _, op := range []receivecontract.OperationID{id, {6}} {
				tr := &receiveTransferRecord{id: retainedViewID(root, op), destinationRoot: root, receiveOpID: op, state: ReceiveTransferPaused,
					retention: engine.ReceiveRetentionCheckpoints, receiveProgress: receiveProgress{completedBytes: saved, checkpoint: checkpointUnknown}}
				app.receives[tr.id] = tr
			}
			app.reconcileRetainedOperationsLocked(root, receivecontract.OperationID{})
			app.reconcileRetainedOperationsLocked(root, id)
			app.mu.Unlock()
			app.work.Wait()
			if calls != 1 {
				t.Fatalf("expected one lookup, got %d", calls)
			}
			for _, row := range app.snapshot().Receives {
				if row.CompletedBytes != saved || row.CheckpointProgress != checkpointUnknown {
					t.Fatalf("unverified progress overwritten: %+v", row)
				}
			}
		})
	}
}

func TestRestoredReceiveSurvivesDefaultChange(t *testing.T) {
	original, current := t.TempDir(), t.TempDir()
	id := receivecontract.OperationID{5}
	share := catalog.ShareInstance{7}
	rules, err := transfer.NewPathSelectionRules([]string{"test.bin"})
	if err != nil {
		t.Fatal(err)
	}
	const saved = 50 << 30
	op := recovery.Operation{ID: id, State: recovery.OperationResumable,
		Retained: &recovery.RetainedMetadata{DestinationName: "test.bin", EntryKind: recovery.OperationKindFile,
			ShareInstance: share, Selection: &rules, PartialFiles: 1, StagedBytes: saved, PartialTotalBytes: 100 << 30}}
	var scans []string
	var starts []engine.ReceiveRequest
	app := newApplication("change-default", dependencies{
		close: func(context.Context) error { return nil }, log: func(string, any) {},
		listRetainedReceives: func(_ context.Context, root string) (recovery.Snapshot, error) {
			scans = append(scans, root)
			if root == original {
				return recovery.Snapshot{Operations: []recovery.Operation{op}}, nil
			}
			return recovery.Snapshot{}, nil
		},
		startReceive: func(_ context.Context, req engine.ReceiveRequest, _ receiveSessionHandle) (receiveTaskHandle, error) {
			starts = append(starts, req)
			return nil, errors.New("stop before network")
		},
	})
	t.Cleanup(func() { _ = app.close() })
	submit := func(req Request) {
		t.Helper()
		if m := app.execute(req); m.Error != nil {
			t.Fatal(m.Error)
		}
		app.work.Wait()
	}
	submit(Request{ID: "1", Command: "receive_refresh_retained", Receive: &ReceiveInput{Destination: original}})
	before := app.snapshot().Receives
	if len(before) != 1 || before[0].Continuation != ReceiveContinuationReopenNeeded {
		t.Fatalf("expected original checkpoint: %+v", before)
	}
	submit(Request{ID: "2", Command: "receive_refresh_retained", Receive: &ReceiveInput{Destination: current}})
	app.mu.Lock()
	session := &receiveSessionRecord{
		id: "connected", handle: newFakeReceiveSession(nil), hasCapability: true, stageActive: true,
		shareInstance: share, state: ReceiveSessionConnected,
	}
	app.receiveStage = session
	app.receiveSessions[session.id] = session
	app.mu.Unlock()
	rows := app.snapshot().Receives
	if len(rows) != 1 || rows[0].OperationID != before[0].OperationID || rows[0].DestinationRoot != original ||
		!rows[0].CanResume || rows[0].displayBytes() != saved {
		t.Fatalf("lost restored task on default change: %+v", rows)
	}
	submit(Request{ID: "3", Command: "receive_download", OperationID: "fresh", Receive: &ReceiveInput{
		SessionID: session.id, Destination: current, SelectionMode: "paths", Paths: []string{"test.bin"},
	}})
	submit(Request{ID: "4", Command: "receive_resume", OperationID: rows[0].OperationID})
	if len(starts) != 2 || starts[0].Destination != current || starts[0].Admission != engine.ReceiveCreateOrResume ||
		starts[1].Destination != original || starts[1].Admission != engine.ReceiveResumeExisting || starts[1].OperationID != id {
		t.Fatalf("unexpected attempts: %+v", starts)
	}
	if len(scans) != 2 || scans[0] != original || scans[1] != current {
		t.Fatalf("unexpected scan: %v", scans)
	}
}

func TestRestoredRecoveryReadsAreScopedAndOrdered(t *testing.T) {
	original, current := t.TempDir(), t.TempDir()
	id := receivecontract.OperationID{9}
	const saved = 50 << 30
	history := func(progress uint64) recovery.Snapshot {
		return recovery.Snapshot{Operations: []recovery.Operation{{
			ID: id, State: recovery.OperationResumable, Retained: &recovery.RetainedMetadata{StagedBytes: progress},
		}}}
	}
	release := make(chan struct{})
	lookups := 0
	app := newApplication("scoped", dependencies{
		close: func(context.Context) error { return nil }, log: func(string, any) {},
		lookupRetainedReceive: func(ctx context.Context, root string, target receivecontract.OperationID) (*recovery.Operation, error) {
			if root != original || target != id {
				t.Errorf("unrelated lookup: %q/%x", root, target)
			}
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			lookups++
			return &history(saved + 3).Operations[0], nil
		},
	})
	t.Cleanup(func() { _ = app.close() })
	app.mu.Lock()
	app.applyRetainedSnapshotLocked(original, history(saved))
	app.applyRetainedSnapshotLocked(current, history(1))
	app.reconcileRetainedOperationsLocked(original, id)
	app.applyRetainedSnapshotLocked(original, history(saved+1))
	app.mu.Unlock()
	close(release)
	app.work.Wait()
	check := func(wantOriginal uint64) {
		t.Helper()
		rows := app.snapshot().Receives
		if len(rows) != 2 || rows[0].DestinationRoot != original || rows[0].displayBytes() != wantOriginal ||
			rows[1].DestinationRoot != current || rows[1].displayBytes() != 1 || rows[0].OperationID == rows[1].OperationID {
			t.Fatalf("incorrect directory reconciliation: %+v", rows)
		}
	}
	check(saved + 1)

	// The last inventory for the old default may update a known operation,
	// but it cannot discover another task after the user has switched away.
	app.mu.Lock()
	targets := app.recoveryTargetsLocked(original, nil)
	app.applyRetainedSnapshotLocked(current, history(1))
	late := history(saved + 2)
	late.Operations = append(late.Operations, recovery.Operation{ID: receivecontract.OperationID{10}, State: recovery.OperationIncomplete})
	app.applyRetainedScanLocked(original, false, targets, late)
	app.mu.Unlock()
	check(saved + 2)

	app.mu.Lock()
	app.reconcileRetainedOperationsLocked(original, id)
	app.mu.Unlock()
	app.work.Wait()
	if lookups != 2 {
		t.Fatalf("expected two targeted reads, got %d", lookups)
	}
	check(saved + 3)

	app.mu.Lock()
	app.applyRetainedSnapshotLocked(original, recovery.Snapshot{})
	app.mu.Unlock()
	if rows := app.snapshot().Receives; len(rows) != 1 || rows[0].DestinationRoot != current {
		t.Fatalf("unrelated task removed: %+v", rows)
	}
}

func TestRestoredReceiveSurvivesUnavailableVolume(t *testing.T) {
	root := filepath.Join(t.TempDir(), "unavailable")
	id := receivecontract.OperationID{1}
	const saved = 50 << 30
	app := newApplication("offline", dependencies{
		close: func(context.Context) error { return nil }, log: func(string, any) {},
		listRetainedReceives: func(ctx context.Context, dir string) (recovery.Snapshot, error) {
			return filesystem.Recovery(filesystem.RecoveryConfig{RootPath: dir}).List(ctx)
		},
	})
	t.Cleanup(func() { _ = app.close() })
	app.mu.Lock()
	app.applyRetainedSnapshotLocked(root, recovery.Snapshot{Operations: []recovery.Operation{{
		ID: id, State: recovery.OperationResumable, Retained: &recovery.RetainedMetadata{StagedBytes: saved},
	}}})
	app.scheduleRetainedRefreshLocked()
	app.mu.Unlock()
	app.work.Wait()
	if rows := app.snapshot().Receives; len(rows) != 1 || rows[0].displayBytes() != saved || rows[0].DestinationRoot != root {
		t.Fatalf("offline volume lost saved progress: %+v", rows)
	}
}

func TestRetainedIdentityUsesNativeDirectoryEquality(t *testing.T) {
	id := receivecontract.OperationID{1}
	root := t.TempDir()
	first := filepath.Join(root, "Downloads")
	second := filepath.Join(root, "downloads")
	if sameDestinationRoot(first, second) != (runtime.GOOS == "windows") ||
		(retainedViewID(first, id) == retainedViewID(second, id)) != sameDestinationRoot(first, second) {
		t.Fatal("directory comparison disagrees with task identity")
	}
}
