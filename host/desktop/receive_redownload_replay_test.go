package desktop

import (
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"

	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/recovery"
)

func TestReceiveRedownloadReplayPreservesNewCheckpoint(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		url, _, _ := testReceiveLinks(t)
		root := t.TempDir()
		oldID, freshID := receivecontract.OperationID{1}, receivecontract.OperationID{2}
		var discarded []receivecontract.OperationID
		var current *fakeReceiveTask
		var starts int
		app := newApplication("session", dependencies{
			close: func(context.Context) error { return nil },
			log:   func(string, any) {},
			discardReceive: func(_ context.Context, _ string, id receivecontract.OperationID, _ receivecontract.DiscardPolicy) (recovery.DiscardReport, error) {
				discarded = append(discarded, id)
				return recovery.DiscardReport{ID: id, Status: recovery.Discarded}, nil
			},
			startReceive: func(context.Context, engine.ReceiveRequest, receiveSessionHandle) (receiveTaskHandle, error) {
				task := newFakeReceiveTask("rx", root)
				task.onCancel = func(ft *fakeReceiveTask) {
					ft.finish(engine.TaskResult[engine.ReceiveResult]{Outcome: engine.OutcomeCancelled})
				}
				task.updateProgress(8192, 2048, 2048, 512, engine.ContentPathRelay)
				current = task
				starts++
				return task, nil
			},
		})
		t.Cleanup(func() { _ = app.close() })

		fail := func(id receivecontract.OperationID) Snapshot {
			t.Helper()
			current.finish(engine.TaskResult[engine.ReceiveResult]{
				Outcome: engine.OutcomeFailed,
				Err:     errors.New("transfer interrupted"),
				Value: engine.ReceiveResult{
					Operation: id,
					Transfer:  transfer.JobResult{Progress: current.Snapshot().Progress},
					Recovery: engine.ReceiveRecoveryOutcome{
						Retention: engine.ReceiveRetentionCheckpoints,
						Reason:    engine.ReceiveRecoveryTransferFailure,
					},
				},
			})
			synctest.Wait()
			snap := app.snapshot()
			if len(snap.Receives) != 1 || snap.Receives[0].State != ReceiveTransferFailed ||
				!snap.Receives[0].CanResume || !snap.Receives[0].CanDiscard || snap.Receives[0].ReceiveOperationID != encodeIdentity(id[:]) {
				t.Fatalf("expected resumable checkpoint %x, got %+v", id, snap.Receives)
			}
			return snap
		}

		if res := app.execute(Request{
			ID: "1", Command: "receive_download", OperationID: "dl",
			Receive: &ReceiveInput{URL: url, Destination: root, SelectionMode: "all"},
		}); res.Error != nil {
			t.Fatal(res.Error)
		}
		synctest.Wait()
		rejected := Request{ID: "2", Command: "receive_redownload", OperationID: "dl"}
		refusal := app.execute(rejected)
		busy := refusal.Error
		if busy == nil || refusal.ReceiveBlocker == nil || refusal.ReceiveBlocker.StartedAttempt != 1 {
			t.Fatal("redownload during a normal download should be rejected")
		}
		fail(oldID)

		request := Request{ID: "3", Command: "receive_redownload", OperationID: "dl", Receive: &ReceiveInput{Connectivity: "relay-only"}}
		if res := app.execute(request); res.Error != nil {
			t.Fatal(res.Error)
		}
		synctest.Wait()
		coalesced := Request{ID: "4", Command: "receive_redownload", OperationID: "dl"}
		if res := app.execute(coalesced); res.Error != nil {
			t.Fatal(res.Error)
		}
		failed := fail(freshID)

		// A lost reply may trigger replay after a different checkpoint has become the row's
		// discard target. Neither an acceptance nor a rejection may be re-evaluated.
		for _, replay := range []Request{request, coalesced} {
			res := app.execute(replay)
			if res.Error != nil || res.Snapshot == nil || res.Snapshot.Revision != failed.Revision ||
				len(res.Snapshot.Receives) != 1 || res.Snapshot.Receives[0].RestartReusableBytes != 2048 {
				t.Fatalf("replay %s changed the failed download or returned a stale snapshot: %+v", replay.ID, res)
			}
		}
		replay := app.execute(rejected)
		if got := replay.Error; got == nil || got.Code != busy.Code || got.Message != busy.Message {
			t.Fatalf("busy rejection changed on replay: got %+v, want %+v", got, busy)
		}
		if replay.ReceiveBlocker == nil || *replay.ReceiveBlocker != *refusal.ReceiveBlocker {
			t.Fatalf("replay rebound failure to a later attempt: %+v, want %+v", replay.ReceiveBlocker, refusal.ReceiveBlocker)
		}
		mismatch := request
		mismatch.Receive = &ReceiveInput{Connectivity: "p2p-only"}
		if res := app.execute(mismatch); res.Error == nil || res.Error.Code != "request_id_conflict" {
			t.Fatal("reusing the request ID with a different connectivity policy must conflict")
		}
		mismatch = request
		mismatch.OperationID = "other"
		if res := app.execute(mismatch); res.Error == nil || res.Error.Code != "request_id_conflict" {
			t.Fatalf("request ID reuse for another transfer: %+v", res.Error)
		}
		if res := app.execute(request); res.Error != nil || res.Snapshot == nil || res.Snapshot.Revision != failed.Revision {
			t.Fatalf("conflict replaced the original receipt: %+v", res)
		}

		synctest.Wait()
		if starts != 2 || !slices.Equal(discarded, []receivecontract.OperationID{oldID}) {
			t.Fatalf("replays caused extra work: starts=%d discarded=%x", starts, discarded)
		}

		// A second explicit confirmation on the same row must still work.
		request.ID = "5"
		if res := app.execute(request); res.Error != nil {
			t.Fatal(res.Error)
		}
		synctest.Wait()
		if starts != 3 || !slices.Equal(discarded, []receivecontract.OperationID{oldID, freshID}) {
			t.Fatalf("starts=%d, discarded=%x", starts, discarded)
		}
	})
}
