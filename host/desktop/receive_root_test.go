package desktop

import (
	"context"
	"errors"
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
			app := newApplication("switch", dependencies{
				log: func(string, any) {}, close: func(context.Context) error { return nil },
				startReceive: func(_ context.Context, req engine.ReceiveRequest, _ receiveSessionHandle) (receiveTaskHandle, error) {
					resumed = req
					return nil, errors.New("stop before network")
				},
				lookupRetainedReceive: func(_ context.Context, root string, target receivecontract.OperationID) (*recovery.Operation, error) {
					if during || root != original || target != id {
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
			app.retainedRoot = original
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
			if row.OperationID != tr.id || history.OperationID != retainedViewID(other.ID) || row.DestinationRoot != original || !row.CanResume || row.RestartReusableBytes != saved ||
				len(row.ItemFailures) != 2 || row.ItemFailures[0] != want || row.ItemFailures[1].Path != "offline" {
				t.Fatalf("lost original recovery or current history: %+v", rows)
			}
			if msg := app.execute(Request{ID: "file", Command: "receive_resume", OperationID: row.OperationID, RestartCheckpoint: block.RestartID}); msg.Error != nil {
				t.Fatal(msg.Error)
			}
			app.work.Wait()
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
			app := newApplication("late", dependencies{
				log: func(string, any) {}, close: func(context.Context) error { return nil },
				lookupRetainedReceive: func(ctx context.Context, _ string, _ receivecontract.OperationID) (*recovery.Operation, error) {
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
			app.retainedRoot = t.TempDir()
			app.receives[tr.id] = tr
			app.reconcileRetainedOperationsLocked(root, id)
			switch reason {
			case "newer inventory":
				app.applyRetainedSnapshotLocked(root, recovery.Snapshot{Operations: []recovery.Operation{{
					ID: id, State: recovery.OperationResumable, Retained: &recovery.RetainedMetadata{StagedBytes: saved},
				}}})
			case "new attempt":
				app.launchReceiveTransferLocked(tr, tr.resumeRequest(""), nil)
			case "replaced task":
				replacement := *tr
				app.receives[tr.id] = &replacement
			case "released operation":
				tr.receiveOpID = receivecontract.OperationID{}
			}
			app.mu.Unlock()
			if reason == "new attempt" {
				waitSnapshotCondition(t, app, func(s Snapshot) bool { return s.Receives[0].State == ReceiveTransferFailed })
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
				tr := &receiveTransferRecord{id: retainedViewID(op), destinationRoot: root, receiveOpID: op, state: ReceiveTransferPaused,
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
