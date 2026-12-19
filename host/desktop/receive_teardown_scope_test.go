package desktop

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/transfer"
	transferfault "github.com/windshare/windshare/core/transfer/fault"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/output"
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
			return len(s.Receives) == 1 && s.Receives[0].State == ReceiveTransferPaused
		})
		rx := snap.Receives[0]
		if rx.Error == nil || rx.Error.EngineCode != string(engine.FailureRelayAccessDenied) ||
			rx.CleanupError == nil || rx.CleanupError.Code != receiveTeardownFailedCode ||
			rx.CleanupScope != receiveCleanupScopeRuntime ||
			!rx.CanResume || !rx.CanRedownload || !rx.CanDiscard || rx.CanDismiss {
			t.Fatalf("view = %+v, want Paused with receive_teardown_failed (scope=runtime), CanResume=true, and preserved primary error", rx)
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
			discardReceive: func(_ context.Context, _ string, _ receivecontract.OperationID, _ receivecontract.DiscardPolicy) (recovery.DiscardReport, error) {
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

		// A separate session confirms the stop while this writer is settling.
		app.mu.Lock()
		instance := catalog.ShareInstance{opID[0]}
		app.receives["dl-stop-runtime-cleanup"].shareInstance = instance
		app.markShareInstanceStoppedLocked(instance)
		app.mu.Unlock()
		task.finish(engine.TaskResult[engine.ReceiveResult]{
			Outcome:      engine.OutcomeFailed,
			FailureClass: engine.FailureNetwork,
			Err:          engine.ReceiveFailure{Code: engine.ReceiveFailureShareStopped},
			CleanupError: errors.New("socket close failed"),
			CleanupClass: engine.FailureLocal,
			Value: engine.ReceiveResult{
				Operation:    opID,
				Destination:  filepath.Join(destRoot, "movie.mkv"),
				CleanupScope: engine.ReceiveCleanupRuntime,
				Recovery: engine.ReceiveRecoveryOutcome{
					Retention: engine.ReceiveRetentionCheckpoints,
					Reason:    engine.ReceiveRecoveryTransferFailure,
				},
			},
		})

		snap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
			return len(s.Receives) == 1 && !s.Receives[0].CanDiscard && s.Receives[0].CanDismiss
		})
		rx := snap.Receives[0]
		if discards.Load() != 1 || rx.Continuation != ReceiveContinuationShareStopped ||
			rx.CleanupError == nil || rx.CleanupError.Code != "receive_teardown_failed" ||
			rx.CleanupScope != receiveCleanupScopeRuntime ||
			rx.CanResume || rx.CanRedownload {
			t.Fatalf("discards=%d view=%+v, want auto-retired checkpoint with receive_teardown_failed (scope=runtime)", discards.Load(), rx)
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
			Outcome:      engine.OutcomeFailed,
			FailureClass: engine.FailureLocal,
			CleanupError: errors.New("socket close failed"),
			CleanupClass: engine.FailureLocal,
			Value: engine.ReceiveResult{
				Operation:    opID,
				Destination:  filepath.Join(destRoot, "bundle"),
				CleanupScope: engine.ReceiveCleanupRuntime,
				Recovery: engine.ReceiveRecoveryOutcome{
					Retention: engine.ReceiveRetentionCleanupPending,
					Reason:    engine.ReceiveRecoveryTransferCompleted,
				},
			},
		})

		snap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
			return len(s.Receives) == 1 && s.Receives[0].Attention == receiveAttentionCleanupPending
		})
		rx := snap.Receives[0]
		if rx.CleanupError == nil || rx.CleanupError.Code != "discard_cleanup_pending" ||
			rx.CleanupScope != receiveCleanupScopeOutput ||
			rx.CanResume || rx.CanRedownload || !rx.CanDiscard {
			t.Fatalf("view = %+v, want discard_cleanup_pending (scope=output) preserved over runtime teardown", rx)
		}
	})

	t.Run("redownload after non-inspection runtime teardown clears stale errors on completion", func(t *testing.T) {
		var opID receivecontract.OperationID
		opID[0] = 0xdb
		outputNoSpaceFault, faultErr := transferfault.NewOutput(transferfault.ScopeOutputPause, transferfault.OutputNoSpace)
		if faultErr != nil {
			t.Fatal(faultErr)
		}
		var startCalls atomic.Int32
		firstTask := newFakeReceiveTask(engine.TaskID("rx-rt-1"), filepath.Join(destRoot, "archive.bin"))
		secondTask := newFakeReceiveTask(engine.TaskID("rx-rt-2"), filepath.Join(destRoot, "archive.bin"))
		app := newApplication("sess", dependencies{
			defaultFrontend: "https://front.example",
			load:            func() (relayconfig.Config, error) { return configured(), nil },
			close:           func(context.Context) error { return nil },
			log:             func(string, any) {},
			startReceive: func(_ context.Context, _ engine.ReceiveRequest, _ receiveSessionHandle) (receiveTaskHandle, error) {
				if startCalls.Add(1) == 1 {
					return firstTask, nil
				}
				return secondTask, nil
			},
			discardReceive: func(_ context.Context, _ string, id receivecontract.OperationID, _ receivecontract.DiscardPolicy) (recovery.DiscardReport, error) {
				return recovery.DiscardReport{ID: id, Status: recovery.Discarded}, nil
			},
		})
		t.Cleanup(func() { _ = app.close() })

		if res := app.execute(Request{
			ID:          "1",
			Command:     "receive_download",
			OperationID: "dl-rt-reset",
			Receive:     &ReceiveInput{URL: fullURL, Destination: destRoot, SelectionMode: "all"},
		}); res.Error != nil {
			t.Fatalf("download: %+v", res.Error)
		}
		firstTask.finish(engine.TaskResult[engine.ReceiveResult]{
			Outcome:      engine.OutcomeFailed,
			FailureClass: engine.FailureLocal,
			Err:          transferfault.Wrap(outputNoSpaceFault, errors.New("disk full")),
			CleanupError: context.DeadlineExceeded,
			CleanupClass: engine.FailureLocal,
			Value: engine.ReceiveResult{
				Operation:    opID,
				Destination:  filepath.Join(destRoot, "archive.bin"),
				CleanupScope: engine.ReceiveCleanupRuntime,
				Recovery: engine.ReceiveRecoveryOutcome{
					Retention: engine.ReceiveRetentionCheckpoints,
					Reason:    engine.ReceiveRecoveryTransferFailure,
				},
			},
		})
		waitSnapshotCondition(t, app, func(s Snapshot) bool {
			return len(s.Receives) == 1 && s.Receives[0].CleanupError != nil && s.Receives[0].CanRedownload
		})

		if res := app.execute(Request{ID: "2", Command: "receive_redownload", OperationID: "dl-rt-reset"}); res.Error != nil {
			t.Fatalf("redownload: %+v", res.Error)
		}
		waitSnapshotCondition(t, app, func(s Snapshot) bool {
			return startCalls.Load() == 2 && len(s.Receives) == 1 && s.Receives[0].CanPause
		})
		secondTask.finish(engine.TaskResult[engine.ReceiveResult]{
			Outcome: engine.OutcomeSuccess,
			Value: engine.ReceiveResult{
				Destination: filepath.Join(destRoot, "archive.bin"),
			},
		})
		done := waitSnapshotCondition(t, app, func(s Snapshot) bool {
			return len(s.Receives) == 1 && s.Receives[0].State == ReceiveTransferCompleted
		})
		if done.Receives[0].Error != nil || done.Receives[0].CleanupError != nil ||
			done.Receives[0].CleanupScope != "" || done.Receives[0].Attention != "" {
			t.Fatalf("completed view must clear both errors, cleanup_scope, and attention, got %+v", done.Receives[0])
		}
	})
}

func TestHostProjectionStripsRedundantLinkErrorsOnAttentionAndGatesInspectionDedup(t *testing.T) {
	fullURL, _, _ := testReceiveLinks(t)
	destRoot := t.TempDir()

	t.Run("share stopped auto-retire cleanup_pending strips redundant share_stopped error", func(t *testing.T) {
		var opID receivecontract.OperationID
		opID[0] = 0xa4
		task := newFakeReceiveTask(engine.TaskID("rx-stop-pending"), filepath.Join(destRoot, "clip.mp4"))
		app := newApplication("sess", dependencies{
			defaultFrontend: "https://front.example",
			load:            func() (relayconfig.Config, error) { return configured(), nil },
			close:           func(context.Context) error { return nil },
			log:             func(string, any) {},
			startReceive: func(_ context.Context, _ engine.ReceiveRequest, _ receiveSessionHandle) (receiveTaskHandle, error) {
				return task, nil
			},
			discardReceive: func(_ context.Context, _ string, id receivecontract.OperationID, _ receivecontract.DiscardPolicy) (recovery.DiscardReport, error) {
				return recovery.DiscardReport{
					ID:        id,
					Status:    recovery.DiscardCleanupPending,
					Attention: recovery.AttentionCleanup,
				}, errors.New("sharing violation")
			},
		})
		t.Cleanup(func() { _ = app.close() })

		if res := app.execute(Request{
			ID:          "1",
			Command:     "receive_download",
			OperationID: "dl-stop-pending",
			Receive:     &ReceiveInput{URL: fullURL, Destination: destRoot, SelectionMode: "all"},
		}); res.Error != nil {
			t.Fatalf("download: %+v", res.Error)
		}
		// A separate session confirms the stop while this writer is settling.
		app.mu.Lock()
		instance := catalog.ShareInstance{opID[0]}
		app.receives["dl-stop-pending"].shareInstance = instance
		app.markShareInstanceStoppedLocked(instance)
		app.mu.Unlock()
		task.finish(engine.TaskResult[engine.ReceiveResult]{
			Outcome:      engine.OutcomeFailed,
			FailureClass: engine.FailureNetwork,
			Err:          engine.ReceiveFailure{Code: engine.ReceiveFailureShareStopped},
			Value: engine.ReceiveResult{
				Operation:   opID,
				Destination: filepath.Join(destRoot, "clip.mp4"),
				Recovery: engine.ReceiveRecoveryOutcome{
					Retention: engine.ReceiveRetentionCheckpoints,
					Reason:    engine.ReceiveRecoveryTransferFailure,
				},
			},
		})

		snap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
			return len(s.Receives) == 1 && s.Receives[0].Attention == receiveAttentionCleanupPending
		})
		rx := snap.Receives[0]
		if rx.Continuation != ReceiveContinuationShareStopped || rx.Error != nil ||
			rx.CleanupError == nil || rx.CleanupError.Code != "discard_cleanup_pending" ||
			rx.CanResume || rx.CanRedownload || !rx.CanDiscard {
			t.Fatalf("view = %+v, want redundant share_stopped stripped once cleanup_pending attention is set", rx)
		}
	})

	t.Run("retained scan attention sync strips redundant share_stopped error", func(t *testing.T) {
		var opID receivecontract.OperationID
		opID[0] = 0xa5
		var shareInstance catalog.ShareInstance
		shareInstance[0] = 0xa6
		task := newFakeReceiveTask(engine.TaskID("rx-scan-attn"), filepath.Join(destRoot, "clip.mp4"))
		app := newApplication("sess", dependencies{
			defaultFrontend: "https://front.example",
			load:            func() (relayconfig.Config, error) { return configured(), nil },
			close:           func(context.Context) error { return nil },
			log:             func(string, any) {},
			startReceive: func(_ context.Context, _ engine.ReceiveRequest, _ receiveSessionHandle) (receiveTaskHandle, error) {
				return task, nil
			},
			listRetainedReceives: func(_ context.Context, _ string) (recovery.Snapshot, error) {
				return recovery.Snapshot{
					Operations: []recovery.Operation{{
						ID:        opID,
						State:     recovery.OperationNeedsAttention,
						Attention: recovery.AttentionDestination,
					}},
				}, nil
			},
		})
		t.Cleanup(func() { _ = app.close() })

		if res := app.execute(Request{
			ID:      "0",
			Command: "receive_refresh_retained",
			Receive: &ReceiveInput{Destination: destRoot},
		}); res.Error != nil {
			t.Fatalf("refresh retained: %+v", res.Error)
		}
		if res := app.execute(Request{
			ID:          "1",
			Command:     "receive_download",
			OperationID: "dl-scan-attn",
			Receive:     &ReceiveInput{URL: fullURL, Destination: destRoot, SelectionMode: "all"},
		}); res.Error != nil {
			t.Fatalf("download: %+v", res.Error)
		}
		task.finish(engine.TaskResult[engine.ReceiveResult]{
			Outcome:      engine.OutcomeFailed,
			FailureClass: engine.FailureNetwork,
			Err:          engine.ReceiveFailure{Code: engine.ReceiveFailureShareStopped},
			Value: engine.ReceiveResult{
				Operation:     opID,
				ShareInstance: shareInstance,
				Destination:   filepath.Join(destRoot, "clip.mp4"),
				Recovery: engine.ReceiveRecoveryOutcome{
					Retention: engine.ReceiveRetentionCheckpoints,
					Reason:    engine.ReceiveRecoveryTransferFailure,
					ShareStop: engine.ReceiveShareStopSender,
				},
			},
		})

		snap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
			return len(s.Receives) == 1 && s.Receives[0].Attention == string(recovery.AttentionDestination)
		})
		rx := snap.Receives[0]
		if rx.Continuation != ReceiveContinuationShareStopped || rx.Error != nil ||
			rx.CanResume || rx.CanRedownload || !rx.CanDiscard {
			t.Fatalf("view = %+v, want redundant share_stopped stripped after retained attention sync", rx)
		}
	})

	t.Run("in-memory inspection avoids fake attention and deduplicates with receive_requires_attention", func(t *testing.T) {
		var opID receivecontract.OperationID
		opID[0] = 0xa7
		var shareInstance catalog.ShareInstance
		shareInstance[0] = 0xa8
		task := newFakeReceiveTask(engine.TaskID("rx-dedup-inspect"), filepath.Join(destRoot, "archive.bin"))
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
			OperationID: "dl-dedup-inspect",
			Receive:     &ReceiveInput{URL: fullURL, Destination: destRoot, SelectionMode: "all"},
		}); res.Error != nil {
			t.Fatalf("download: %+v", res.Error)
		}
		task.finish(engine.TaskResult[engine.ReceiveResult]{
			Outcome:      engine.OutcomeFailed,
			FailureClass: engine.FailureLocal,
			CleanupError: errors.New("authority close failed"),
			CleanupClass: engine.FailureLocal,
			Value: engine.ReceiveResult{
				Operation:     opID,
				ShareInstance: shareInstance,
				Destination:   filepath.Join(destRoot, "archive.bin"),
				CleanupScope:  engine.ReceiveCleanupOutput,
				Recovery: engine.ReceiveRecoveryOutcome{
					Retention: engine.ReceiveRetentionCheckpoints,
					Reason:    engine.ReceiveRecoveryTransferFailure,
				}.WithInspectionRequired(),
			},
		})
		snap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
			return len(s.Receives) == 1 && s.Receives[0].State == ReceiveTransferFailed
		})
		rx := snap.Receives[0]
		if rx.Attention != "" || rx.CleanupScope != receiveCleanupScopeOutput ||
			rx.CanResume || !rx.CanRedownload || !rx.CanDiscard || rx.RestartReusableBytes != 0 {
			t.Fatalf("view = %+v, want no fake attention, scope=output, CanRedownload+CanDiscard", rx)
		}

		app.mu.Lock()
		rules, _ := transfer.NewSelectionRules(true, nil)
		ownerID, dedupErr := app.deduplicateReceiveDownloadLocked(
			"dl-dedup-inspect-2", "", nil, shareInstance, app.receives["dl-dedup-inspect"].capability,
			engine.ConnectivityAuto, destRoot, rules,
		)
		app.mu.Unlock()
		if ownerID != "" || dedupErr == nil {
			t.Fatalf("expected retained inspection record to deduplicate")
		}
		reqErr, ok := dedupErr.(requestError)
		if !ok || reqErr.code != "receive_requires_attention" {
			t.Fatalf("dedup error = %#v, want receive_requires_attention", dedupErr)
		}
		want := ReceiveBlocker{TransferID: rx.OperationID, ReceiveOperationID: rx.ReceiveOperationID, StartedAttempt: rx.Attempt, Revision: snap.Revision}
		if reqErr.blocker == nil || *reqErr.blocker != want {
			t.Fatalf("dedup blocker = %+v, want %+v", reqErr.blocker, want)
		}
	})
}

func TestReceiveRuntimeCleanupCompletedAndPausedProjection(t *testing.T) {
	fullURL, _, _ := testReceiveLinks(t)
	destRoot := t.TempDir()

	for _, racedWithPause := range []bool{false, true} {
		name := "completed transfer with runtime teardown stays Completed"
		if racedWithPause {
			name = "completed transfer raced with pause and runtime teardown stays Completed"
		}
		t.Run(name, func(t *testing.T) {
			var opID receivecontract.OperationID
			opID[0] = 0xb1
			var sawOverride atomic.Bool
			treeSettlement, err := transfer.NewDirectTreeSettlement(transfer.DirectTreeSettlementSuccess)
			if err != nil {
				t.Fatal(err)
			}
			settled, settleErr := engine.SettleReceive(engine.ReceiveSettlementInput{
				Result: transfer.JobResult{
					Outcome:        transfer.DirectTreeOutcomeSuccess,
					Settlement:     treeSettlement,
					SucceededFiles: 1,
					Progress: transfer.ReceiveProgressSnapshot{
						Discovery:       transfer.DiscoveryComplete,
						CountersExact:   true,
						DiscoveredFiles: 1,
						DiscoveredBytes: 4_096,
						PublishedFiles:  1,
						PublishedBytes:  4_096,
						VerifiedBytes:   4_096,
						FileOutcomes:    transfer.FileOutcomeSummary{DownloadedFiles: 1},
					},
				},
				RuntimeCleanupError: errors.New("udp socket close failed"),
				Operation:           opID,
				Destination:         filepath.Join(destRoot, "done.bin"),
				Retirement:          output.OperationRetired,
			})
			if settleErr != nil {
				t.Fatal(settleErr)
			}

			task := newFakeReceiveTask(engine.TaskID("rx-done-rt"), filepath.Join(destRoot, "done.bin"))
			app := newApplication("sess", dependencies{
				defaultFrontend: "https://front.example",
				load:            func() (relayconfig.Config, error) { return configured(), nil },
				close:           func(context.Context) error { return nil },
				log: func(event string, _ any) {
					if event == "host.receive_pause_overridden" {
						sawOverride.Store(true)
					}
				},
				startReceive: func(_ context.Context, _ engine.ReceiveRequest, _ receiveSessionHandle) (receiveTaskHandle, error) {
					return task, nil
				},
			})
			t.Cleanup(func() { _ = app.close() })

			if res := app.execute(Request{
				ID:          "1",
				Command:     "receive_download",
				OperationID: "dl-done-rt",
				Receive:     &ReceiveInput{URL: fullURL, Destination: destRoot, SelectionMode: "all"},
			}); res.Error != nil {
				t.Fatalf("download: %+v", res.Error)
			}
			waitSnapshotCondition(t, app, func(s Snapshot) bool {
				return len(s.Receives) == 1 && s.Receives[0].CanPause
			})
			if racedWithPause {
				if res := app.execute(Request{ID: "2", Command: "receive_pause", OperationID: "dl-done-rt"}); res.Error != nil {
					t.Fatalf("pause: %+v", res.Error)
				}
				waitSnapshotCondition(t, app, func(s Snapshot) bool {
					return len(s.Receives) == 1 && s.Receives[0].State == ReceiveTransferPausing
				})
			}

			task.finish(engine.TaskResult[engine.ReceiveResult]{Completion: settled})
			snap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
				return len(s.Receives) == 1 && s.Receives[0].State == ReceiveTransferCompleted
			})
			rx := snap.Receives[0]
			if rx.Error != nil || rx.Attention != "" ||
				rx.CleanupError == nil || rx.CleanupError.Code != "receive_teardown_failed" ||
				rx.CleanupScope != receiveCleanupScopeRuntime ||
				rx.CanResume || rx.CanRedownload || rx.CanDiscard || !rx.CanDismiss ||
				rx.RestartReusableBytes != 0 {
				t.Fatalf("completed runtime teardown view = %+v", rx)
			}
			encoded, err := json.Marshal(rx)
			if err != nil {
				t.Fatalf("marshal ReceiveView: %v", err)
			}
			if !strings.Contains(string(encoded), `"cleanup_scope":"runtime"`) {
				t.Fatalf("expected cleanup_scope=runtime in JSON, got %s", encoded)
			}
			if sawOverride.Load() {
				t.Fatalf("completed transfer with runtime teardown must not log host.receive_pause_overridden")
			}
		})
	}

	t.Run("user pause with runtime teardown stays Paused and transitions to Partial on share stop", func(t *testing.T) {
		var opID receivecontract.OperationID
		opID[0] = 0xb2
		var shareInstance catalog.ShareInstance
		shareInstance[0] = 0xb3
		var (
			sawOverride atomic.Bool
			discards    atomic.Int32
		)
		task := newFakeReceiveTask(engine.TaskID("rx-pause-rt"), filepath.Join(destRoot, "photos"))
		app := newApplication("sess", dependencies{
			defaultFrontend: "https://front.example",
			load:            func() (relayconfig.Config, error) { return configured(), nil },
			close:           func(context.Context) error { return nil },
			log: func(event string, _ any) {
				if event == "host.receive_pause_overridden" {
					sawOverride.Store(true)
				}
			},
			startReceive: func(_ context.Context, _ engine.ReceiveRequest, _ receiveSessionHandle) (receiveTaskHandle, error) {
				return task, nil
			},
			discardReceive: func(_ context.Context, _ string, _ receivecontract.OperationID, _ receivecontract.DiscardPolicy) (recovery.DiscardReport, error) {
				discards.Add(1)
				return recovery.DiscardReport{Status: recovery.Discarded}, nil
			},
		})
		t.Cleanup(func() { _ = app.close() })

		if res := app.execute(Request{
			ID:          "1",
			Command:     "receive_download",
			OperationID: "dl-pause-rt",
			Receive:     &ReceiveInput{URL: fullURL, Destination: destRoot, SelectionMode: "all"},
		}); res.Error != nil {
			t.Fatalf("download: %+v", res.Error)
		}
		waitSnapshotCondition(t, app, func(s Snapshot) bool {
			return len(s.Receives) == 1 && s.Receives[0].CanPause
		})
		task.updateProgress(10_000, 4_000, 2_000, 0, engine.ContentPathDirect)
		if res := app.execute(Request{ID: "2", Command: "receive_pause", OperationID: "dl-pause-rt"}); res.Error != nil {
			t.Fatalf("pause: %+v", res.Error)
		}
		waitSnapshotCondition(t, app, func(s Snapshot) bool {
			return len(s.Receives) == 1 && s.Receives[0].State == ReceiveTransferPausing
		})

		settled, settleErr := engine.SettleReceive(engine.ReceiveSettlementInput{
			Result: transfer.JobResult{
				Outcome:                 transfer.DirectTreeOutcomePaused,
				TerminationInterruption: transfer.TransferInterruptionCanceled,
				TerminationCause:        context.Canceled,
				Progress: transfer.ReceiveProgressSnapshot{
					DiscoveredFiles:      3,
					DiscoveredBytes:      10_000,
					PublishedFiles:       1,
					PublishedBytes:       2_000,
					VerifiedBytes:        4_000,
					RestartReusableBytes: 4_000,
					Discovery:            transfer.DiscoveryComplete,
					CountersExact:        true,
				},
			},
			ContextError:        context.Canceled,
			RuntimeCleanupError: errors.New("socket close failed"),
			Operation:           opID,
			Destination:         filepath.Join(destRoot, "photos"),
		})
		if settleErr != nil {
			t.Fatal(settleErr)
		}
		if settled.Outcome != engine.OutcomePaused || settled.Err == nil || settled.Value.CleanupScope != engine.ReceiveCleanupRuntime {
			t.Fatalf("expected orthogonal Paused settlement for user pause + runtime cleanup, got %+v", settled)
		}
		settled.Value.ShareInstance = shareInstance
		settled.Value.Recovery.Retention = engine.ReceiveRetentionCheckpoints

		task.finish(engine.TaskResult[engine.ReceiveResult]{Completion: settled})
		snap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
			return len(s.Receives) == 1 && s.Receives[0].State == ReceiveTransferPaused
		})
		rx := snap.Receives[0]
		if rx.Error != nil || rx.Attention != "" ||
			rx.CleanupError == nil || rx.CleanupError.Code != "receive_teardown_failed" ||
			rx.CleanupScope != receiveCleanupScopeRuntime ||
			!rx.CanResume || !rx.CanRedownload || !rx.CanDiscard || rx.CanDismiss ||
			rx.RestartReusableBytes != 4_000 {
			t.Fatalf("paused runtime teardown view = %+v", rx)
		}
		if sawOverride.Load() {
			t.Fatalf("user pause with runtime teardown must not log host.receive_pause_overridden")
		}

		// Subsequent share stop must keep Partial (not Failed) for published files
		// and auto-retire the dead checkpoint while preserving the runtime notice.
		app.mu.Lock()
		app.markShareInstanceStoppedLocked(shareInstance)
		app.snapshotLocked()
		app.mu.Unlock()
		stoppedSnap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
			return len(s.Receives) == 1 && !s.Receives[0].CanDiscard && s.Receives[0].CanDismiss
		})
		stopped := stoppedSnap.Receives[0]
		if discards.Load() != 1 || stopped.State != ReceiveTransferPartial ||
			stopped.Continuation != ReceiveContinuationShareStopped ||
			stopped.CleanupError == nil || stopped.CleanupScope != receiveCleanupScopeRuntime {
			t.Fatalf("share-stopped paused runtime teardown view = %+v (discards=%d)", stopped, discards.Load())
		}
	})
}

func TestSyncOwnedReceiveInspectionClearsOnlyWhenDiskHealthyAndIdle(t *testing.T) {
	fullURL, _, _ := testReceiveLinks(t)
	destRoot := t.TempDir()
	terminalTransport, err := transferfault.NewSession(transferfault.ScopeSessionTerminal, transferfault.SessionTransport)
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name               string
		primaryErr         error
		reason             engine.ReceiveRecoveryReason
		diskOp             recovery.Operation
		wantState          ReceiveTransferState
		wantAttention      string
		wantHasErr         bool
		wantHasCleanupErr  bool
		wantCleanupScope   string
		wantCanResume      bool
		wantCanRedownload  bool
		wantReusableBytes  uint64
		wantClearedLog     bool
		expectResumeAccept bool
	}{
		{
			name:   "healthy idle resumable checkpoint without primary error recovers to Paused and allows Resume",
			reason: engine.ReceiveRecoveryTransferFailure,
			diskOp: recovery.Operation{
				State: recovery.OperationResumable,
				Retained: &recovery.RetainedMetadata{
					DestinationName: "big.iso",
					EntryKind:       recovery.OperationKindFile,
					StagedBytes:     8_192,
				},
			},
			wantState:          ReceiveTransferPaused,
			wantCanResume:      true,
			wantCanRedownload:  true,
			wantReusableBytes:  8_192,
			wantClearedLog:     true,
			expectResumeAccept: true,
		},
		{
			name:       "healthy idle resumable checkpoint with primary error keeps Failed+Error and unlocks Retry",
			primaryErr: transferfault.Wrap(terminalTransport, errors.New("session disconnected")),
			reason:     engine.ReceiveRecoveryTransferFailure,
			diskOp: recovery.Operation{
				State: recovery.OperationResumable,
				Retained: &recovery.RetainedMetadata{
					DestinationName: "big.iso",
					EntryKind:       recovery.OperationKindFile,
					StagedBytes:     8_192,
				},
			},
			wantState:          ReceiveTransferFailed,
			wantHasErr:         true,
			wantCanResume:      true,
			wantCanRedownload:  true,
			wantReusableBytes:  8_192,
			wantClearedLog:     true,
			expectResumeAccept: true,
		},
		{
			name:   "leaked task lock (Running=true) stays inspection-gated and preserves output cleanup error",
			reason: engine.ReceiveRecoveryTransferFailure,
			diskOp: recovery.Operation{
				State:   recovery.OperationIncomplete,
				Running: true,
			},
			wantState:         ReceiveTransferFailed,
			wantHasCleanupErr: true,
			wantCleanupScope:  receiveCleanupScopeOutput,
			wantCanResume:     false,
			wantCanRedownload: true,
			wantReusableBytes: 0,
		},
		{
			name:   "real on-disk OperationNeedsAttention blocks both Resume and Redownload",
			reason: engine.ReceiveRecoveryTransferFailure,
			diskOp: recovery.Operation{
				State:     recovery.OperationNeedsAttention,
				Attention: recovery.AttentionDestination,
			},
			wantState:         ReceiveTransferFailed,
			wantAttention:     string(recovery.AttentionDestination),
			wantHasCleanupErr: true,
			wantCleanupScope:  receiveCleanupScopeOutput,
			wantCanResume:     false,
			wantCanRedownload: false,
			wantReusableBytes: 0,
		},
		{
			name:   "non-retryable contract failure stays blocked even if disk scan sees OperationResumable",
			reason: engine.ReceiveRecoveryContractFailure,
			diskOp: recovery.Operation{
				State: recovery.OperationResumable,
			},
			wantState:         ReceiveTransferFailed,
			wantHasCleanupErr: true,
			wantCleanupScope:  receiveCleanupScopeOutput,
			wantCanResume:     false,
			wantCanRedownload: true,
			wantReusableBytes: 0,
		},
	}

	for idx, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var opID, sentinelID receivecontract.OperationID
			opID[0] = byte(0xc0 + idx)
			sentinelID[0] = byte(0xd0 + idx)
			tc.diskOp.ID = opID

			var (
				mu            sync.Mutex
				scanPhase     int
				startCalls    int
				sawClearedLog bool
			)
			firstTask := newFakeReceiveTask(engine.TaskID("rx-health-1"), filepath.Join(destRoot, "big.iso"))
			resumedTask := newFakeReceiveTask(engine.TaskID("rx-health-2"), filepath.Join(destRoot, "big.iso"))
			app := newApplication("sess", dependencies{
				defaultFrontend: "https://front.example",
				load:            func() (relayconfig.Config, error) { return configured(), nil },
				close:           func(context.Context) error { return nil },
				log: func(event string, _ any) {
					if event == "host.receive_inspection_cleared" {
						mu.Lock()
						sawClearedLog = true
						mu.Unlock()
					}
				},
				startReceive: func(_ context.Context, _ engine.ReceiveRequest, _ receiveSessionHandle) (receiveTaskHandle, error) {
					mu.Lock()
					startCalls++
					call := startCalls
					mu.Unlock()
					if call == 1 {
						return firstTask, nil
					}
					return resumedTask, nil
				},
				listRetainedReceives: func(_ context.Context, _ string) (recovery.Snapshot, error) {
					mu.Lock()
					phase := scanPhase
					mu.Unlock()
					if phase == 0 {
						return recovery.Snapshot{}, nil
					}
					return recovery.Snapshot{
						Operations: []recovery.Operation{
							tc.diskOp,
							{
								ID:    sentinelID,
								State: recovery.OperationResumable,
								Retained: &recovery.RetainedMetadata{
									DestinationName: "sentinel.bin",
									EntryKind:       recovery.OperationKindFile,
								},
							},
						},
					}, nil
				},
			})
			t.Cleanup(func() { _ = app.close() })

			if res := app.execute(Request{
				ID:      "0",
				Command: "receive_refresh_retained",
				Receive: &ReceiveInput{Destination: destRoot},
			}); res.Error != nil {
				t.Fatalf("refresh retained: %+v", res.Error)
			}
			// The initial scan must read the empty inventory before the fixture advances.
			// Otherwise it can publish the sentinel while the download is still preparing.
			app.work.Wait()
			if res := app.execute(Request{
				ID:          "1",
				Command:     "receive_download",
				OperationID: "dl-health",
				Receive:     &ReceiveInput{URL: fullURL, Destination: destRoot, SelectionMode: "all"},
			}); res.Error != nil {
				t.Fatalf("download: %+v", res.Error)
			}
			waitSnapshotCondition(t, app, func(s Snapshot) bool {
				return len(s.Receives) == 1 && s.Receives[0].CanPause
			})

			mu.Lock()
			scanPhase = 1
			mu.Unlock()
			firstTask.finish(engine.TaskResult[engine.ReceiveResult]{
				Outcome:      engine.OutcomeFailed,
				FailureClass: engine.FailureLocal,
				Err:          tc.primaryErr,
				CleanupError: errors.New("authority close failed"),
				CleanupClass: engine.FailureLocal,
				Value: engine.ReceiveResult{
					Operation:    opID,
					Destination:  filepath.Join(destRoot, "big.iso"),
					CleanupScope: engine.ReceiveCleanupOutput,
					Transfer: transfer.JobResult{
						Progress: transfer.ReceiveProgressSnapshot{
							DiscoveredFiles:      1,
							DiscoveredBytes:      16_384,
							VerifiedBytes:        8_192,
							RestartReusableBytes: 8_192,
							Discovery:            transfer.DiscoveryComplete,
							CountersExact:        true,
						},
					},
					Recovery: engine.ReceiveRecoveryOutcome{
						Retention: engine.ReceiveRetentionCheckpoints,
						Reason:    tc.reason,
					}.WithInspectionRequired(),
				},
			})

			// Wait until the post-settlement retained scan has completed (sentinel row appears).
			snap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
				for _, r := range s.Receives {
					if r.OperationID == retainedViewID(destRoot, sentinelID) {
						return true
					}
				}
				return false
			})
			var rx ReceiveView
			found := false
			for _, r := range snap.Receives {
				if r.OperationID == "dl-health" {
					rx = r
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("dl-health missing from snapshot: %+v", snap.Receives)
			}
			if rx.State != tc.wantState || rx.Attention != tc.wantAttention ||
				(rx.Error != nil) != tc.wantHasErr ||
				(rx.CleanupError != nil) != tc.wantHasCleanupErr ||
				rx.CleanupScope != tc.wantCleanupScope ||
				rx.CanResume != tc.wantCanResume ||
				rx.CanRedownload != tc.wantCanRedownload ||
				!rx.CanDiscard || rx.RestartReusableBytes != tc.wantReusableBytes {
				t.Fatalf("post-scan view = %+v", rx)
			}
			mu.Lock()
			gotClearedLog := sawClearedLog
			mu.Unlock()
			if gotClearedLog != tc.wantClearedLog {
				t.Fatalf("saw host.receive_inspection_cleared = %t, want %t", gotClearedLog, tc.wantClearedLog)
			}
			if tc.expectResumeAccept {
				if res := app.execute(Request{ID: "2", Command: "receive_resume", OperationID: "dl-health"}); res.Error != nil {
					t.Fatalf("receive_resume after healthy scan = %+v, want nil", res.Error)
				}
				waitSnapshotCondition(t, app, func(s Snapshot) bool {
					mu.Lock()
					calls := startCalls
					mu.Unlock()
					return calls == 2
				})
				resumedTask.finish(engine.TaskResult[engine.ReceiveResult]{
					Outcome: engine.OutcomeSuccess,
					Value: engine.ReceiveResult{
						Destination: filepath.Join(destRoot, "big.iso"),
					},
				})
				waitSnapshotCondition(t, app, func(s Snapshot) bool {
					for _, r := range s.Receives {
						if r.OperationID == "dl-health" && r.State == ReceiveTransferCompleted {
							return true
						}
					}
					return false
				})
			} else if tc.wantAttention != "" {
				for _, cmd := range []string{"receive_resume", "receive_redownload"} {
					if res := app.execute(Request{ID: cmd, Command: cmd, OperationID: "dl-health"}); res.Error == nil || res.Error.Code != "output_needs_attention" {
						t.Fatalf("%s on disk attention = %+v, want output_needs_attention", cmd, res.Error)
					}
				}
			} else if res := app.execute(Request{ID: "2", Command: "receive_resume", OperationID: "dl-health"}); res.Error == nil {
				t.Fatalf("expected receive_resume to stay rejected for %q", tc.name)
			}
		})
	}
}
