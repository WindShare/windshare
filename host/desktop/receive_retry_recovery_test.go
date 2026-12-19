package desktop

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/recovery"
)

func TestInterruptedResumeRechecksOriginalConflict(t *testing.T) {
	const saved = 50 << 30
	id := receivecontract.OperationID{1}
	block := recovery.BlockedItem{
		PathKnown: true, ArtifactPath: "folder/video", Reason: recovery.BlockedRevisionConflict,
		ReviewTarget: receivecontract.ReviewTarget{Kind: receivecontract.ReviewTemporaryFile, Path: ".windshare-tmp/" + encodeIdentity(id[:]) + "/video.part"},
		RestartID:    strings.Repeat("ab", 32),
	}
	operation := recovery.Operation{
		ID: id, State: recovery.OperationResumable, BlockedItems: recovery.BlockedItems{block},
		Retained: &recovery.RetainedMetadata{EntryKind: recovery.OperationKindDirectory, StagedBytes: saved},
	}
	for _, tc := range []struct {
		name         string
		admit, pause bool
		read         string
	}{
		{"rejected before first inventory", false, false, "first"},
		{"rejected after checkpoint changed", false, false, "changed"},
		{"rejected while offline", false, false, "offline"},
		{"connection failed while offline", true, false, "offline"},
		{"paused during connection", true, true, "changed"},
		{"conflict resolved", true, false, "resolved"},
		{"operation gone", false, false, "missing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			task := newFakeReceiveTask("retry", root)
			next := operation
			current := block
			reads := 0
			app := newApplication("retry", dependencies{
				log: func(string, any) {}, close: func(context.Context) error { return nil },
				startReceive: func(_ context.Context, req engine.ReceiveRequest, _ receiveSessionHandle) (receiveTaskHandle, error) {
					if req.Admission != engine.ReceiveResumeExisting || req.OperationID != id || req.Output != nil {
						t.Errorf("ordinary resume inherited a restart or lost its operation: %+v", req)
					}
					if !tc.admit {
						return nil, errors.New("start rejected")
					}
					return task, nil
				},
				listRetainedReceives: func(context.Context, string) (recovery.Snapshot, error) {
					t.Error("interrupted resume scanned the entire directory")
					return recovery.Snapshot{}, nil
				},
				lookupRetainedReceive: func(_ context.Context, dir string, op receivecontract.OperationID) (*recovery.Operation, error) {
					reads++
					if dir != root || op != id {
						t.Errorf("unexpected lookup %q/%x", dir, op)
					}
					switch tc.read {
					case "changed":
						current.RestartID = strings.Repeat("cd", 32)
						next.BlockedItems = recovery.BlockedItems{current}
					case "offline":
						current.RestartID = ""
						return nil, errors.New("offline")
					case "resolved":
						next.BlockedItems = nil
					case "missing":
						return nil, nil
					}
					return &next, nil
				},
			})
			t.Cleanup(func() { _ = app.close() })
			tr := newReceiveTransferFromRetained(retainedRecordFromOperation(root, operation))
			tr.state, tr.canRetry = ReceiveTransferPartial, true
			if tc.read == "first" {
				tr = &receiveTransferRecord{id: "live", state: ReceiveTransferPartial, canRetry: true,
					destinationRoot: root, receiveOpID: id, retention: engine.ReceiveRetentionCheckpoints}
				tr.itemFailures = projectReceiveItemFailures(engine.ReceiveItemFailures{Files: []engine.ReceiveFileFailure{{
					Path: block.ArtifactPath, Kind: engine.ReceiveFileFailureItemBlocked, ItemBlock: transfer.ItemBlockRevisionConflict,
				}}})
			}
			app.mu.Lock()
			app.discoveryRoot = root
			app.receives[tr.id] = tr
			app.mu.Unlock()
			if msg := app.execute(Request{ID: "continue", Command: "receive_resume", OperationID: tr.id}); msg.Error != nil {
				t.Fatal(msg.Error)
			}
			app.work.Wait()
			if tc.admit {
				result := engine.TaskResult[engine.ReceiveResult]{Outcome: engine.OutcomeFailed, FailureClass: engine.FailureNetwork, Err: errors.New("connection failed")}
				result.Value.Recovery.Reason = engine.ReceiveRecoveryTransferFailure
				if tc.pause {
					if msg := app.execute(Request{ID: "pause", Command: "receive_pause", OperationID: tr.id}); msg.Error != nil {
						t.Fatal(msg.Error)
					}
					result = engine.TaskResult[engine.ReceiveResult]{Outcome: engine.OutcomeCancelled}
				}
				task.finish(result)
				app.snapshot()
				app.work.Wait()
			}
			row := app.snapshot().Receives[0]
			if reads != 1 || !row.CanResume || !row.CanDiscard || row.ReceiveOperationID != encodeIdentity(id[:]) ||
				(row.State == ReceiveTransferPaused) != tc.pause || (row.Error == nil) != tc.pause {
				t.Fatalf("reads=%d, lost retry outcome or operation: %+v", reads, row)
			}
			if row.PendingResumeBytes != saved || row.RestartReusableBytes != saved {
				t.Fatalf("saved progress not reconciled: %+v", row)
			}
			switch tc.read {
			case "resolved", "missing":
				if len(row.ItemFailures) != 0 {
					t.Fatalf("stale conflicts: %+v", row.ItemFailures)
				}
			default:
				if len(row.ItemFailures) != 1 || row.ItemFailures[0].ReviewTarget != block.ReviewTarget || row.ItemFailures[0].RestartID != current.RestartID {
					t.Fatalf("wrong location or restart authority: %+v", row.ItemFailures)
				}
			}
			if tc.read != "first" {
				msg := app.execute(Request{ID: "old-revision", Command: "receive_resume", OperationID: tr.id, RestartCheckpoint: block.RestartID})
				if msg.Error == nil || msg.Error.Code != "receive_discard_target_changed" {
					t.Fatalf("accepted an unverified restart: %+v", msg)
				}
			}
		})
	}
}

func TestPauseDuringResumeAdmissionReadsOnlyOnceIdle(t *testing.T) {
	for _, queued := range []bool{false, true} {
		name := "pause"
		if queued {
			name = "pause with queued restart"
		}
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			op := recovery.Operation{ID: receivecontract.OperationID{1}, State: recovery.OperationResumable, Retained: &recovery.RetainedMetadata{StagedBytes: 42}}
			starts, reads := 0, 0
			app := newApplication("pause", dependencies{
				log: func(string, any) {}, close: func(context.Context) error { return nil },
				startReceive: func(ctx context.Context, req engine.ReceiveRequest, _ receiveSessionHandle) (receiveTaskHandle, error) {
					starts++
					if starts == 1 {
						<-ctx.Done()
						return nil, ctx.Err()
					}
					if req.Output != nil || req.OperationID != op.ID {
						t.Error("queued resume inherited checkpoint approval or lost its operation")
					}
					return nil, errors.New("queued start rejected")
				},
				lookupRetainedReceive: func(context.Context, string, receivecontract.OperationID) (*recovery.Operation, error) {
					reads++
					return &op, nil
				},
			})
			t.Cleanup(func() { _ = app.close() })
			tr := newReceiveTransferFromRetained(retainedRecordFromOperation(root, op))
			tr.state, tr.canRetry = ReceiveTransferPaused, true
			app.mu.Lock()
			app.receives[tr.id] = tr
			app.launchReceiveTransferLocked(tr, tr.resumeRequest("confirmed-once"), nil)
			err := app.receivePauseLocked(Request{OperationID: tr.id})
			if queued {
				tr.restartOnSettle = &receiveRestartRequest{}
			}
			app.mu.Unlock()
			if err != nil {
				t.Fatal(err)
			}
			app.work.Wait()
			row := app.snapshot().Receives[0]
			wantStarts, wantState := 1, ReceiveTransferPaused
			if queued {
				wantStarts, wantState = 2, ReceiveTransferFailed
			}
			if starts != wantStarts || reads != 1 || row.State != wantState || !row.CanResume {
				t.Fatalf("starts=%d reads=%d state=%s canResume=%t", starts, reads, row.State, row.CanResume)
			}
		})
	}
}
