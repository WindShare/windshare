package desktop

import (
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/windshare/windshare/core/transfer"
	transferfault "github.com/windshare/windshare/core/transfer/fault"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/recovery"
	"github.com/windshare/windshare/engine/relayconfig"
	v2 "github.com/windshare/windshare/relay/protocol/v2"
	"github.com/windshare/windshare/transport/relayv2"
)

func TestReceiveRuntimeCleanupScopePreservesResumeAndAutoRetire(t *testing.T) {
	fullURL, _, _ := testReceiveLinks(t)
	destRoot := t.TempDir()
	terminalTransport, err := transferfault.NewSession(transferfault.ScopeSessionTerminal, transferfault.SessionTransport)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("runtime teardown failure with retained checkpoints keeps resume enabled and uses teardown code", func(t *testing.T) {
		var opID receivecontract.OperationID
		opID[0] = 0xa1
		settled, settleErr := engine.SettleReceive(engine.ReceiveSettlementInput{
			Result: transfer.JobResult{
				Outcome:          transfer.DirectTreeOutcomePaused,
				TerminationFault: terminalTransport,
			},
			ReplacementError:    &relayv2.RelayError{Code: v2.ErrorAccessDenied},
			RuntimeCleanupError: errors.New("udp socket close failed"),
			Operation:           opID,
			Destination:         filepath.Join(destRoot, "archive.bin"),
		})
		if settleErr != nil {
			t.Fatal(settleErr)
		}
		settled.Value.Recovery.Retention = engine.ReceiveRetentionCheckpoints

		task := newFakeReceiveTask(engine.TaskID("rx-runtime-cleanup"), filepath.Join(destRoot, "archive.bin"))
		app := newApplication("sess", dependencies{
			defaultFrontend: "https://front.example",
			load:            func() (relayconfig.Config, error) { return configured(), nil },
			close:           func(context.Context) error { return nil },
			log:             func(string, any) {},
			startReceive: func(_ context.Context, _ engine.ReceiveRequest, _ receiveSessionHandle) (receiveTaskHandle, error) {
				return task, nil
			},
		})
		t.Cleanup(func() { _ = app.close() })

		if res := app.execute(Request{
			ID:          "1",
			Command:     "receive_download",
			OperationID: "dl-runtime-cleanup",
			Receive:     &ReceiveInput{URL: fullURL, Destination: destRoot, SelectionMode: "all"},
		}); res.Error != nil {
			t.Fatalf("download: %+v", res.Error)
		}
		waitSnapshotCondition(t, app, func(s Snapshot) bool {
			return len(s.Receives) == 1 && s.Receives[0].CanPause
		})

		task.finish(engine.TaskResult[engine.ReceiveResult]{Completion: settled})
		snap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
			return len(s.Receives) == 1 && s.Receives[0].State == ReceiveTransferFailed
		})
		rx := snap.Receives[0]
		if rx.Error == nil || rx.Error.EngineCode != string(engine.FailureRelayAccessDenied) ||
			rx.CleanupError == nil || rx.CleanupError.Code != "receive_teardown_failed" ||
			!rx.CanResume || !rx.CanRedownload || !rx.CanDiscard || rx.CanDismiss {
			t.Fatalf("view = %+v, want receive_teardown_failed with CanResume=true and preserved primary error", rx)
		}
	})

	t.Run("share stopped with runtime teardown failure still auto-retires dead checkpoint", func(t *testing.T) {
		var opID receivecontract.OperationID
		opID[0] = 0xa2
		var discards atomic.Int32
		task := newFakeReceiveTask(engine.TaskID("rx-stop-runtime-cleanup"), filepath.Join(destRoot, "movie.mkv"))
		app := newApplication("sess", dependencies{
			defaultFrontend: "https://front.example",
			load:            func() (relayconfig.Config, error) { return configured(), nil },
			close:           func(context.Context) error { return nil },
			log:             func(string, any) {},
			startReceive: func(_ context.Context, _ engine.ReceiveRequest, _ receiveSessionHandle) (receiveTaskHandle, error) {
				return task, nil
			},
			discardReceive: func(_ context.Context, _ string, _ receivecontract.OperationID) (recovery.DiscardReport, error) {
				discards.Add(1)
				return recovery.DiscardReport{Status: recovery.Discarded}, nil
			},
		})
		t.Cleanup(func() { _ = app.close() })

		if res := app.execute(Request{
			ID:          "1",
			Command:     "receive_download",
			OperationID: "dl-stop-runtime-cleanup",
			Receive:     &ReceiveInput{URL: fullURL, Destination: destRoot, SelectionMode: "all"},
		}); res.Error != nil {
			t.Fatalf("download: %+v", res.Error)
		}
		waitSnapshotCondition(t, app, func(s Snapshot) bool {
			return len(s.Receives) == 1 && s.Receives[0].CanPause
		})

		task.finish(engine.TaskResult[engine.ReceiveResult]{
			Completion: engine.TaskCompletion[engine.ReceiveResult]{
				Settlement: engine.TaskSettlement{
					Outcome:      engine.OutcomeFailed,
					FailureClass: engine.FailureNetwork,
					Err:          engine.ReceiveFailure{Code: engine.ReceiveFailureShareStopped},
					CleanupError: errors.New("socket close failed"),
					CleanupClass: engine.FailureLocal,
				},
				Value: engine.ReceiveResult{
					Operation:    opID,
					Destination:  filepath.Join(destRoot, "movie.mkv"),
					CleanupScope: engine.ReceiveCleanupRuntime,
					Recovery: engine.ReceiveRecoveryOutcome{
						Retention: engine.ReceiveRetentionCheckpoints,
						Reason:    engine.ReceiveRecoveryTransferFailure,
						ShareStop: engine.ReceiveShareStopSender,
					},
				},
			},
		})

		snap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
			return len(s.Receives) == 1 && !s.Receives[0].CanDiscard && s.Receives[0].CanDismiss
		})
		rx := snap.Receives[0]
		if discards.Load() != 1 || rx.Continuation != ReceiveContinuationShareStopped ||
			rx.CleanupError == nil || rx.CleanupError.Code != "receive_teardown_failed" ||
			rx.CanResume || rx.CanRedownload {
			t.Fatalf("discards=%d view=%+v, want auto-retired checkpoint with receive_teardown_failed", discards.Load(), rx)
		}
	})

	t.Run("cleanup pending does not let runtime teardown code mask pending disk cleanup", func(t *testing.T) {
		var opID receivecontract.OperationID
		opID[0] = 0xa3
		task := newFakeReceiveTask(engine.TaskID("rx-pending-runtime"), filepath.Join(destRoot, "bundle"))
		app := newApplication("sess", dependencies{
			defaultFrontend: "https://front.example",
			load:            func() (relayconfig.Config, error) { return configured(), nil },
			close:           func(context.Context) error { return nil },
			log:             func(string, any) {},
			startReceive: func(_ context.Context, _ engine.ReceiveRequest, _ receiveSessionHandle) (receiveTaskHandle, error) {
				return task, nil
			},
		})
		t.Cleanup(func() { _ = app.close() })

		if res := app.execute(Request{
			ID:          "1",
			Command:     "receive_download",
			OperationID: "dl-pending-runtime",
			Receive:     &ReceiveInput{URL: fullURL, Destination: destRoot, SelectionMode: "all"},
		}); res.Error != nil {
			t.Fatalf("download: %+v", res.Error)
		}
		waitSnapshotCondition(t, app, func(s Snapshot) bool {
			return len(s.Receives) == 1 && s.Receives[0].CanPause
		})

		task.finish(engine.TaskResult[engine.ReceiveResult]{
			Completion: engine.TaskCompletion[engine.ReceiveResult]{
				Settlement: engine.TaskSettlement{
					Outcome:      engine.OutcomeFailed,
					FailureClass: engine.FailureLocal,
					CleanupError: errors.New("socket close failed"),
					CleanupClass: engine.FailureLocal,
				},
				Value: engine.ReceiveResult{
					Operation:    opID,
					Destination:  filepath.Join(destRoot, "bundle"),
					CleanupScope: engine.ReceiveCleanupRuntime,
					Recovery: engine.ReceiveRecoveryOutcome{
						Retention: engine.ReceiveRetentionCleanupPending,
						Reason:    engine.ReceiveRecoveryTransferCompleted,
					},
				},
			},
		})

		snap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
			return len(s.Receives) == 1 && s.Receives[0].Attention == receiveAttentionCleanupPending
		})
		rx := snap.Receives[0]
		if rx.CleanupError == nil || rx.CleanupError.Code != "discard_cleanup_pending" ||
			rx.CanResume || rx.CanRedownload || !rx.CanDiscard {
			t.Fatalf("view = %+v, want discard_cleanup_pending preserved over runtime teardown", rx)
		}
	})
}
