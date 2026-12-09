package desktop

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync"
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

func TestReceivePausePreservesAuthoritativeFailures(t *testing.T) {
	fullURL, _, _ := testReceiveLinks(t)
	destRoot := t.TempDir()
	var opID, blockingOp receivecontract.OperationID
	opID[0] = 0xc1
	blockingOp[0] = 0xc2
	outputIO, err := transferfault.NewOutput(transferfault.ScopeOutputPause, transferfault.OutputStateIO)
	if err != nil {
		t.Fatal(err)
	}
	retiredCloseCompletion, err := engine.SettleReceive(engine.ReceiveSettlementInput{
		Result: transfer.JobResult{
			Outcome:           transfer.DirectTreeOutcomePaused,
			SettlementFailure: transferfault.Wrap(outputIO, errors.New("close dirLock failed")),
			SettlementFault:   outputIO,
			SucceededFiles:    1,
			Progress: transfer.ReceiveProgressSnapshot{
				Discovery:       transfer.DiscoveryComplete,
				CountersExact:   true,
				DiscoveredFiles: 1,
				DiscoveredBytes: 1_024,
				PublishedFiles:  1,
				PublishedBytes:  1_024,
				VerifiedBytes:   1_024,
				FileOutcomes:    transfer.FileOutcomeSummary{DownloadedFiles: 1},
			},
		},
		Operation:   opID,
		Destination: filepath.Join(destRoot, "archive.bin"),
		Retirement:  output.OperationRetired,
	})
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name              string
		result            engine.TaskResult[engine.ReceiveResult]
		wantState         ReceiveTransferState
		wantContinuation  ReceiveContinuation
		wantAttention     string
		wantErr           bool
		wantCleanupErr    bool
		wantCleanupScope  string
		wantCanResume     bool
		wantCanRedownload bool
		wantCanDiscard    bool
		wantCanDismiss    bool
		wantItemFailures  int
		wantBlockedLog    bool
	}{
		{
			name: "cleanup-only failure with retained checkpoints",
			result: engine.TaskResult[engine.ReceiveResult]{
				Outcome:      engine.OutcomeFailed,
				FailureClass: engine.FailureLocal,
				CleanupError: errors.New("authority close failed"),
				CleanupClass: engine.FailureLocal,
				Value: engine.ReceiveResult{
					Operation:   opID,
					Destination: filepath.Join(destRoot, "archive.bin"),
					Recovery: engine.ReceiveRecoveryOutcome{
						Retention: engine.ReceiveRetentionCheckpoints,
						Reason:    engine.ReceiveRecoveryTransferFailure,
					}.WithInspectionRequired(),
				},
			},
			wantState:         ReceiveTransferFailed,
			wantContinuation:  ReceiveContinuationReady,
			wantAttention:     "",
			wantErr:           false,
			wantCleanupErr:    true,
			wantCleanupScope:  receiveCleanupScopeOutput,
			wantCanResume:     false,
			wantCanRedownload: true,
			wantCanDiscard:    true,
			wantCanDismiss:    false,
		},
		{
			name: "primary failure with orthogonal cleanup error",
			result: engine.TaskResult[engine.ReceiveResult]{
				Outcome:      engine.OutcomeFailed,
				FailureClass: engine.FailureLocal,
				Err:          transferfault.Wrap(outputIO, errors.New("write failed")),
				CleanupError: errors.New("authority close failed"),
				CleanupClass: engine.FailureLocal,
				Value: engine.ReceiveResult{
					Operation:   opID,
					Destination: filepath.Join(destRoot, "archive.bin"),
					Recovery: engine.ReceiveRecoveryOutcome{
						Retention: engine.ReceiveRetentionCheckpoints,
						Reason:    engine.ReceiveRecoveryTransferFailure,
					}.WithInspectionRequired(),
				},
			},
			wantState:         ReceiveTransferFailed,
			wantContinuation:  ReceiveContinuationReady,
			wantAttention:     "",
			wantErr:           true,
			wantCleanupErr:    true,
			wantCleanupScope:  receiveCleanupScopeOutput,
			wantCanResume:     false,
			wantCanRedownload: true,
			wantCanDiscard:    true,
			wantCanDismiss:    false,
		},
		{
			name: "cleanup error alone implies inspection even without needs_inspection reason",
			result: engine.TaskResult[engine.ReceiveResult]{
				Outcome:      engine.OutcomeFailed,
				FailureClass: engine.FailureLocal,
				CleanupError: errors.New("native close failed"),
				CleanupClass: engine.FailureLocal,
				Value: engine.ReceiveResult{
					Destination: destRoot,
					Recovery: engine.ReceiveRecoveryOutcome{
						Retention: engine.ReceiveRetentionNone,
						Reason:    engine.ReceiveRecoveryTransferFailure,
					},
				},
			},
			wantState:         ReceiveTransferFailed,
			wantContinuation:  ReceiveContinuationReady,
			wantErr:           false,
			wantCleanupErr:    true,
			wantCleanupScope:  receiveCleanupScopeOutput,
			wantCanResume:     false,
			wantCanRedownload: false,
			wantCanDiscard:    false,
			wantCanDismiss:    true,
		},
		{
			name: "needs inspection on OutcomePaused preserves fault and disables resume",
			result: engine.TaskResult[engine.ReceiveResult]{
				Outcome:      engine.OutcomePaused,
				FailureClass: engine.FailureLocal,
				Err:          errors.New("output operation not idle"),
				Value: engine.ReceiveResult{
					Operation:   opID,
					Destination: filepath.Join(destRoot, "archive.bin"),
					Recovery: engine.ReceiveRecoveryOutcome{
						Retention: engine.ReceiveRetentionCheckpoints,
						Reason:    engine.ReceiveRecoveryTransferFailure,
					}.WithInspectionRequired(),
				},
			},
			wantState:         ReceiveTransferPaused,
			wantContinuation:  ReceiveContinuationReady,
			wantAttention:     "",
			wantErr:           true,
			wantCanResume:     false,
			wantCanRedownload: true,
			wantCanDiscard:    true,
			wantCanDismiss:    false,
		},
		{
			name: "blocked preparation needs inspection raced with pause",
			result: engine.TaskResult[engine.ReceiveResult]{
				Outcome:      engine.OutcomeFailed,
				FailureClass: engine.FailureLocal,
				Err:          errors.New("existing operation needs attention"),
				Value: engine.ReceiveResult{
					BlockingOperation: blockingOp,
					OutputAttention:   recovery.AttentionCleanup,
					Destination:       destRoot,
					Recovery: engine.ReceiveRecoveryOutcome{
						Retention: engine.ReceiveRetentionNone,
						Reason:    engine.ReceiveRecoveryOutputAttention,
					},
				},
			},
			wantState:         ReceiveTransferFailed,
			wantContinuation:  ReceiveContinuationReady,
			wantErr:           true,
			wantCanResume:     false,
			wantCanRedownload: false,
			wantCanDiscard:    false,
			wantCanDismiss:    true,
			wantBlockedLog:    true,
		},
		{
			name: "non-retryable selection missing OutcomeFailed",
			result: engine.TaskResult[engine.ReceiveResult]{
				Outcome:      engine.OutcomeFailed,
				FailureClass: engine.FailureUsage,
				Err:          errors.New("selection target missing"),
				Value: engine.ReceiveResult{
					Destination: destRoot,
					Recovery: engine.ReceiveRecoveryOutcome{
						Retention: engine.ReceiveRetentionNone,
						Reason:    engine.ReceiveRecoverySelectionMissing,
					},
				},
			},
			wantState:         ReceiveTransferFailed,
			wantContinuation:  ReceiveContinuationReady,
			wantErr:           true,
			wantCanResume:     false,
			wantCanRedownload: true,
			wantCanDiscard:    false,
			wantCanDismiss:    true,
		},
		{
			name: "unclassified settlement contract failure OutcomeFailed fails closed",
			result: engine.TaskResult[engine.ReceiveResult]{
				Outcome:      engine.OutcomeFailed,
				FailureClass: engine.FailureLocal,
				Err:          engine.ErrInvalidReceiveResult,
				Value: engine.ReceiveResult{
					Destination: destRoot,
				},
			},
			wantState:         ReceiveTransferFailed,
			wantContinuation:  ReceiveContinuationReady,
			wantErr:           true,
			wantCanResume:     false,
			wantCanRedownload: true,
			wantCanDiscard:    false,
			wantCanDismiss:    true,
		},
		{
			name: "non-retryable source omitted OutcomePartial",
			result: engine.TaskResult[engine.ReceiveResult]{
				Outcome:      engine.OutcomePartial,
				FailureClass: engine.FailureLocal,
				Err:          errors.New("source entries omitted"),
				Value: engine.ReceiveResult{
					Destination: filepath.Join(destRoot, "photos"),
					Transfer: transfer.JobResult{
						Progress: transfer.ReceiveProgressSnapshot{
							PublishedFiles:       3,
							PublishedBytes:       3_000,
							SourceOmittedEntries: 1,
						},
					},
					Recovery: engine.ReceiveRecoveryOutcome{
						Retention: engine.ReceiveRetentionNone,
						Reason:    engine.ReceiveRecoverySourceOmitted,
					},
				},
			},
			wantState:         ReceiveTransferPartial,
			wantContinuation:  ReceiveContinuationReady,
			wantErr:           true,
			wantCanResume:     false,
			wantCanRedownload: true,
			wantCanDiscard:    false,
			wantCanDismiss:    true,
		},
		{
			name: "source-changed exhaustion raced with pause preserves item failures",
			result: engine.TaskResult[engine.ReceiveResult]{
				Outcome:      engine.OutcomePartial,
				FailureClass: engine.FailureSourceDrift,
				Err:          errors.New("source changed"),
				Value: engine.ReceiveResult{
					Operation:   opID,
					Destination: filepath.Join(destRoot, "photos"),
					Transfer: transfer.JobResult{
						Progress: transfer.ReceiveProgressSnapshot{
							PublishedFiles: 2,
							PublishedBytes: 2_000,
						},
					},
					ItemFailures: engine.ReceiveItemFailures{
						Files: []engine.ReceiveFileFailure{
							{Path: "photos/a.bin", Kind: engine.ReceiveFileFailureSourceChanged},
						},
					},
					Recovery: engine.ReceiveRecoveryOutcome{
						Retention:   engine.ReceiveRetentionDiscarded,
						Reason:      engine.ReceiveRecoveryTransferFailure,
						SourceDrift: engine.ReceiveSourceDriftExhausted,
					},
				},
			},
			wantState:         ReceiveTransferPartial,
			wantContinuation:  ReceiveContinuationSourceChanged,
			wantErr:           false,
			wantCanResume:     false,
			wantCanRedownload: false,
			wantCanDiscard:    false,
			wantCanDismiss:    true,
			wantItemFailures:  1,
		},
		{
			name:              "finalize retired trailing close failure settles failed not paused",
			result:            engine.TaskResult[engine.ReceiveResult]{Completion: retiredCloseCompletion},
			wantState:         ReceiveTransferFailed,
			wantContinuation:  ReceiveContinuationReady,
			wantErr:           false,
			wantCleanupErr:    true,
			wantCleanupScope:  receiveCleanupScopeOutput,
			wantCanResume:     false,
			wantCanRedownload: false,
			wantCanDiscard:    false,
			wantCanDismiss:    true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if !tc.result.Settlement.Valid() {
				t.Fatalf("test fixture violates orthogonal Settlement contract: %+v", tc.result.Settlement)
			}
			task := newFakeReceiveTask(engine.TaskID("rx-pause-fault"), filepath.Join(destRoot, "archive.bin"))
			var (
				mu             sync.Mutex
				startCalls     int
				sawOverrideLog bool
				sawBlockedLog  bool
			)
			app := newApplication("sess", dependencies{
				defaultFrontend: "https://front.example",
				load:            func() (relayconfig.Config, error) { return configured(), nil },
				close:           func(context.Context) error { return nil },
				log: func(event string, _ any) {
					mu.Lock()
					defer mu.Unlock()
					switch event {
					case "host.receive_pause_overridden":
						sawOverrideLog = true
					case "host.receive_blocked_attempt_settled":
						sawBlockedLog = true
					}
				},
				startReceive: func(_ context.Context, _ engine.ReceiveRequest, _ receiveSessionHandle) (receiveTaskHandle, error) {
					mu.Lock()
					startCalls++
					mu.Unlock()
					return task, nil
				},
			})
			t.Cleanup(func() { _ = app.close() })

			if res := app.execute(Request{
				ID:          "1",
				Command:     "receive_download",
				OperationID: "dl-1",
				Receive:     &ReceiveInput{URL: fullURL, Destination: destRoot, SelectionMode: "all"},
			}); res.Error != nil {
				t.Fatalf("download: %+v", res.Error)
			}
			waitSnapshotCondition(t, app, func(s Snapshot) bool {
				return len(s.Receives) == 1 && s.Receives[0].CanPause
			})

			if res := app.execute(Request{ID: "2", Command: "receive_pause", OperationID: "dl-1"}); res.Error != nil {
				t.Fatalf("pause: %+v", res.Error)
			}
			waitSnapshotCondition(t, app, func(s Snapshot) bool {
				return len(s.Receives) == 1 && s.Receives[0].State == ReceiveTransferPausing
			})

			if tc.wantBlockedLog {
				// Queue a restart during Pausing to verify blocked settlement cancels it.
				var shareInstance catalog.ShareInstance
				shareInstance[0] = 0xc3
				app.mu.Lock()
				tr := app.receives["dl-1"]
				tr.shareInstance = shareInstance
				tr.restartOnSettle = &receiveRestartRequest{
					capability:   tr.capability,
					connectivity: tr.connectivity,
				}
				app.mu.Unlock()
			}

			task.finish(tc.result)
			snap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
				return len(s.Receives) == 1 && s.Receives[0].State == tc.wantState
			})
			rx := snap.Receives[0]
			if rx.Continuation != tc.wantContinuation ||
				rx.Attention != tc.wantAttention ||
				(rx.Error != nil) != tc.wantErr ||
				(rx.CleanupError != nil) != tc.wantCleanupErr ||
				rx.CleanupScope != tc.wantCleanupScope ||
				rx.CanResume != tc.wantCanResume ||
				rx.CanRedownload != tc.wantCanRedownload ||
				rx.CanDiscard != tc.wantCanDiscard ||
				rx.CanDismiss != tc.wantCanDismiss ||
				len(rx.ItemFailures) != tc.wantItemFailures {
				t.Fatalf("settled view = %+v", rx)
			}
			if res := app.execute(Request{ID: "3", Command: "receive_resume", OperationID: "dl-1"}); res.Error == nil {
				t.Fatalf("expected receive_resume to reject %q", tc.name)
			}
			if !tc.wantCanRedownload {
				if res := app.execute(Request{ID: "4", Command: "receive_redownload", OperationID: "dl-1"}); res.Error == nil {
					t.Fatalf("expected receive_redownload to reject %q", tc.name)
				}
			}

			mu.Lock()
			gotOverrideLog := sawOverrideLog
			gotBlockedLog := sawBlockedLog
			gotStarts := startCalls
			mu.Unlock()
			if !gotOverrideLog {
				t.Fatalf("expected host.receive_pause_overridden log for %q", tc.name)
			}
			if gotBlockedLog != tc.wantBlockedLog {
				t.Fatalf("saw host.receive_blocked_attempt_settled = %t, want %t", gotBlockedLog, tc.wantBlockedLog)
			}
			if gotStarts != 1 {
				t.Fatalf("startReceive calls = %d, want 1 (must not auto-restart)", gotStarts)
			}
		})
	}
}

func TestReceivePausePreservesCleanPauseOnRetryableOutcomes(t *testing.T) {
	fullURL, _, _ := testReceiveLinks(t)
	destRoot := t.TempDir()
	var opID receivecontract.OperationID
	opID[0] = 0xc9

	cases := []struct {
		name           string
		result         engine.TaskResult[engine.ReceiveResult]
		wantCanDiscard bool
		wantCanDismiss bool
	}{
		{
			name: "pause during preparation settles as retryable OutcomeFailed",
			result: engine.TaskResult[engine.ReceiveResult]{
				Outcome:      engine.OutcomeFailed,
				FailureClass: engine.FailureLocal,
				Err:          context.Canceled,
				Value: engine.ReceiveResult{
					Destination: destRoot,
					Recovery: engine.ReceiveRecoveryOutcome{
						Retention: engine.ReceiveRetentionNone,
						Reason:    engine.ReceiveRecoveryTransferFailure,
					},
				},
			},
			wantCanDiscard: false,
			wantCanDismiss: true,
		},
		{
			name: "pause during transfer settles as retryable OutcomePaused with interrupted items",
			result: engine.TaskResult[engine.ReceiveResult]{
				Outcome:      engine.OutcomePaused,
				FailureClass: engine.FailureLocal,
				Err:          context.Canceled,
				Value: engine.ReceiveResult{
					Operation:   opID,
					Destination: filepath.Join(destRoot, "movie.mkv"),
					ItemFailures: engine.ReceiveItemFailures{
						Files: []engine.ReceiveFileFailure{
							{Path: "movie.mkv", Kind: engine.ReceiveFileFailureInterrupted},
						},
					},
					Recovery: engine.ReceiveRecoveryOutcome{
						Retention: engine.ReceiveRetentionCheckpoints,
						Reason:    engine.ReceiveRecoveryTransferFailure,
					},
				},
			},
			wantCanDiscard: true,
			wantCanDismiss: false,
		},
		{
			name: "pause racing with retryable transient network fault stays cleanly paused",
			result: engine.TaskResult[engine.ReceiveResult]{
				Outcome:      engine.OutcomePaused,
				FailureClass: engine.FailureNetwork,
				Err:          errors.New("session disconnected"),
				Value: engine.ReceiveResult{
					Operation:   opID,
					Destination: filepath.Join(destRoot, "movie.mkv"),
					Recovery: engine.ReceiveRecoveryOutcome{
						Retention: engine.ReceiveRetentionCheckpoints,
						Reason:    engine.ReceiveRecoveryTransferFailure,
					},
				},
			},
			wantCanDiscard: true,
			wantCanDismiss: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			task := newFakeReceiveTask(engine.TaskID("rx-pause-clean"), filepath.Join(destRoot, "movie.mkv"))
			var (
				mu             sync.Mutex
				sawOverrideLog bool
			)
			app := newApplication("sess", dependencies{
				defaultFrontend: "https://front.example",
				load:            func() (relayconfig.Config, error) { return configured(), nil },
				close:           func(context.Context) error { return nil },
				log: func(event string, _ any) {
					if event == "host.receive_pause_overridden" {
						mu.Lock()
						sawOverrideLog = true
						mu.Unlock()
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
				OperationID: "dl-clean",
				Receive:     &ReceiveInput{URL: fullURL, Destination: destRoot, SelectionMode: "all"},
			}); res.Error != nil {
				t.Fatalf("download: %+v", res.Error)
			}
			waitSnapshotCondition(t, app, func(s Snapshot) bool {
				return len(s.Receives) == 1 && s.Receives[0].CanPause
			})

			if res := app.execute(Request{ID: "2", Command: "receive_pause", OperationID: "dl-clean"}); res.Error != nil {
				t.Fatalf("pause: %+v", res.Error)
			}
			waitSnapshotCondition(t, app, func(s Snapshot) bool {
				return len(s.Receives) == 1 && s.Receives[0].State == ReceiveTransferPausing
			})

			task.finish(tc.result)
			snap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
				return len(s.Receives) == 1 && s.Receives[0].State == ReceiveTransferPaused
			})
			rx := snap.Receives[0]
			if rx.Error != nil || len(rx.ItemFailures) != 0 || rx.OmittedItemFailures != 0 ||
				!rx.CanResume || !rx.CanRedownload || rx.CanDiscard != tc.wantCanDiscard || rx.CanDismiss != tc.wantCanDismiss {
				t.Fatalf("clean pause view = %+v", rx)
			}

			mu.Lock()
			gotOverrideLog := sawOverrideLog
			mu.Unlock()
			if gotOverrideLog {
				t.Fatalf("clean retryable pause must not log host.receive_pause_overridden")
			}
		})
	}
}

func TestReceiveFinalizeRetiredCloseFailureSettlesFailed(t *testing.T) {
	fullURL, _, _ := testReceiveLinks(t)
	destRoot := t.TempDir()
	var opID receivecontract.OperationID
	opID[0] = 0xd7
	outputIO, err := transferfault.NewOutput(transferfault.ScopeOutputPause, transferfault.OutputStateIO)
	if err != nil {
		t.Fatal(err)
	}
	settled, err := engine.SettleReceive(engine.ReceiveSettlementInput{
		Result: transfer.JobResult{
			Outcome:           transfer.DirectTreeOutcomePaused,
			SettlementFailure: transferfault.Wrap(outputIO, errors.New("close ctrlDir failed")),
			SettlementFault:   outputIO,
			SucceededFiles:    1,
			Progress: transfer.ReceiveProgressSnapshot{
				Discovery:       transfer.DiscoveryComplete,
				CountersExact:   true,
				DiscoveredFiles: 1,
				DiscoveredBytes: 2_048,
				PublishedFiles:  1,
				PublishedBytes:  2_048,
				VerifiedBytes:   2_048,
				FileOutcomes:    transfer.FileOutcomeSummary{DownloadedFiles: 1},
			},
		},
		Operation:   opID,
		Destination: filepath.Join(destRoot, "archive.bin"),
		Retirement:  output.OperationRetired,
	})
	if err != nil {
		t.Fatal(err)
	}

	task := newFakeReceiveTask(engine.TaskID("rx-retired-close"), filepath.Join(destRoot, "archive.bin"))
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
		OperationID: "dl-retired",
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
	if rx.Continuation != ReceiveContinuationReady || rx.Attention != "" || rx.Error != nil ||
		rx.CleanupError == nil || rx.CleanupError.Code != "receive_cleanup_failed" ||
		rx.CleanupError.EngineCode != string(engine.FailureOutputFailed) ||
		rx.CanResume || rx.CanRedownload || rx.CanDiscard || !rx.CanDismiss {
		t.Fatalf("retired trailing close view = %+v, want Failed with CleanupError only and dismissible without cleanup_pending", rx)
	}
}

func TestReceiveFinalizeCleanupPendingProjectsOrthogonalCleanupErrorAndSourceOmitted(t *testing.T) {
	fullURL, _, _ := testReceiveLinks(t)
	destRoot := t.TempDir()
	outputBusy, err := transferfault.NewOutput(transferfault.ScopeOutputPause, transferfault.OutputFileAlreadyActive)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name             string
		sourceOmitted    uint64
		wantPrimaryCode  string
		wantCleanupEC    string
	}{
		{
			name:          "sharing violation projects cleanup_error only without write error",
			sourceOmitted: 0,
			wantCleanupEC: string(engine.FailureOutputBusy),
		},
		{
			name:            "sharing violation with source omissions preserves both primary and cleanup errors",
			sourceOmitted:   2,
			wantPrimaryCode: string(engine.FailureSourceOmitted),
			wantCleanupEC:   string(engine.FailureOutputBusy),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var opID receivecontract.OperationID
			opID[0] = 0xd9
			settled, err := engine.SettleReceive(engine.ReceiveSettlementInput{
				Result: transfer.JobResult{
					Outcome:           transfer.DirectTreeOutcomePaused,
					SettlementFailure: transferfault.Wrap(outputBusy, errors.New("sharing violation")),
					SettlementFault:   outputBusy,
					SucceededFiles:    1,
					Progress: transfer.ReceiveProgressSnapshot{
						Discovery:            transfer.DiscoveryComplete,
						CountersExact:        true,
						DiscoveredFiles:      1,
						DiscoveredBytes:      2_048,
						PublishedFiles:       1,
						PublishedBytes:       2_048,
						VerifiedBytes:        2_048,
						SourceOmittedEntries: tc.sourceOmitted,
						FileOutcomes:         transfer.FileOutcomeSummary{DownloadedFiles: 1},
					},
				},
				Operation:   opID,
				Destination: filepath.Join(destRoot, "archive.bin"),
				Retirement:  output.OperationCleanupPending,
			})
			if err != nil {
				t.Fatal(err)
			}
			task := newFakeReceiveTask(engine.TaskID("rx-cleanup-pending"), filepath.Join(destRoot, "archive.bin"))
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
				OperationID: "dl-cleanup-pending",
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
			if rx.Attention != receiveAttentionCleanupPending || rx.CanResume || rx.CanRedownload || !rx.CanDiscard || rx.CanDismiss {
				t.Fatalf("cleanup pending view = %+v, want cleanup_pending with CanDiscard only", rx)
			}
			if tc.wantPrimaryCode == "" {
				if rx.Error != nil {
					t.Fatalf("unexpected primary Error = %+v, want nil", rx.Error)
				}
			} else if rx.Error == nil || rx.Error.EngineCode != tc.wantPrimaryCode {
				t.Fatalf("primary Error = %+v, want engine_code=%q", rx.Error, tc.wantPrimaryCode)
			}
			if rx.CleanupError == nil || rx.CleanupError.Code != "receive_cleanup_failed" ||
				rx.CleanupError.EngineCode != tc.wantCleanupEC {
				t.Fatalf("CleanupError = %+v, want receive_cleanup_failed/%s", rx.CleanupError, tc.wantCleanupEC)
			}
		})
	}
}

func TestReceiveCleanupTimeoutPreservesPrimaryFailureInDesktopView(t *testing.T) {
	fullURL, _, _ := testReceiveLinks(t)
	destRoot := t.TempDir()
	var opID receivecontract.OperationID
	opID[0] = 0xd8
	outputNoSpace, err := transferfault.NewOutput(transferfault.ScopeOutputPause, transferfault.OutputNoSpace)
	if err != nil {
		t.Fatal(err)
	}
	terminalTransport, err := transferfault.NewSession(transferfault.ScopeSessionTerminal, transferfault.SessionTransport)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name           string
		input          engine.ReceiveSettlementInput
		wantEngineCode engine.FailureCode
	}{
		{
			name: "disk full preserved over cleanup timeout",
			input: engine.ReceiveSettlementInput{
				Result: transfer.JobResult{
					Outcome:          transfer.DirectTreeOutcomePaused,
					TerminationFault: outputNoSpace,
				},
				OutputCleanupError: context.DeadlineExceeded,
				Operation:          opID,
				Destination:  filepath.Join(destRoot, "archive.bin"),
			},
			wantEngineCode: engine.FailureOutputNoSpace,
		},
		{
			name: "relay access denied preserved over cleanup timeout",
			input: engine.ReceiveSettlementInput{
				Result: transfer.JobResult{
					Outcome:          transfer.DirectTreeOutcomePaused,
					TerminationFault: terminalTransport,
				},
				ReplacementError:   &relayv2.RelayError{Code: v2.ErrorAccessDenied},
				OutputCleanupError: context.DeadlineExceeded,
				Operation:          opID,
				Destination:      filepath.Join(destRoot, "archive.bin"),
			},
			wantEngineCode: engine.FailureRelayAccessDenied,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			settled, settleErr := engine.SettleReceive(tc.input)
			if settleErr != nil {
				t.Fatal(settleErr)
			}
			settled.Value.Recovery.Retention = engine.ReceiveRetentionCheckpoints
			task := newFakeReceiveTask(engine.TaskID("rx-cleanup-primary"), filepath.Join(destRoot, "archive.bin"))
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
				OperationID: "dl-cleanup",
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
			if rx.Attention != "" ||
				rx.RestartReusableBytes != 0 ||
				rx.Error == nil || rx.Error.EngineCode != string(tc.wantEngineCode) ||
				rx.CleanupError == nil || rx.CleanupError.Code != "receive_cleanup_failed" ||
				rx.CleanupError.EngineCode != string(engine.FailureDeadline) ||
				rx.CleanupScope != receiveCleanupScopeOutput ||
				rx.CanResume || !rx.CanRedownload || !rx.CanDiscard {
				t.Fatalf("view = %+v, want EngineCode=%q and orthogonal CleanupError=deadline (scope=output) with inspection-gated resume and discard-first redownload", rx, tc.wantEngineCode)
			}
			if res := app.execute(Request{ID: "resume", Command: "receive_resume", OperationID: "dl-cleanup"}); res.Error == nil {
				t.Fatalf("receive_resume expected rejection during inspection, got nil")
			}
			encoded, marshalErr := json.Marshal(rx)
			if marshalErr != nil {
				t.Fatalf("marshal ReceiveView: %v", marshalErr)
			}
			if !strings.Contains(string(encoded), `"cleanup_error":{`) || !strings.Contains(string(encoded), `"cleanup_scope":"output"`) {
				t.Fatalf("expected cleanup_error and cleanup_scope in JSON wire view, got %s", encoded)
			}
		})
	}
}

func TestReceiveCleanupErrorOrthogonalProjectionAndReset(t *testing.T) {
	fullURL, _, _ := testReceiveLinks(t)
	destRoot := t.TempDir()
	sourceChangedFault, err := transferfault.NewSource(transferfault.ScopeFileLocal, transferfault.SourceRevisionChanged)
	if err != nil {
		t.Fatal(err)
	}
	outputContractFault, err := transferfault.NewOutput(transferfault.ScopeOutputPause, transferfault.OutputContract)
	if err != nil {
		t.Fatal(err)
	}
	outputNoSpaceFault, err := transferfault.NewOutput(transferfault.ScopeOutputPause, transferfault.OutputNoSpace)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("source exhausted with cleanup error deduplicates primary error and keeps cleanup error", func(t *testing.T) {
		var opID receivecontract.OperationID
		opID[0] = 0xd9
		var (
			mu                  sync.Mutex
			sawCleanupStateLogs int
		)
		task := newFakeReceiveTask(engine.TaskID("rx-src-clean"), filepath.Join(destRoot, "photo.jpg"))
		app := newApplication("sess", dependencies{
			defaultFrontend: "https://front.example",
			load:            func() (relayconfig.Config, error) { return configured(), nil },
			close:           func(context.Context) error { return nil },
			log: func(event string, data any) {
				if event != "host.receive_state" {
					return
				}
				fields, ok := data.(map[string]any)
				if ok && fields["cleanup_error_code"] == "receive_cleanup_failed" {
					mu.Lock()
					sawCleanupStateLogs++
					mu.Unlock()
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
			OperationID: "dl-src-clean",
			Receive:     &ReceiveInput{URL: fullURL, Destination: destRoot, SelectionMode: "all"},
		}); res.Error != nil {
			t.Fatalf("download: %+v", res.Error)
		}
		task.finish(engine.TaskResult[engine.ReceiveResult]{
			Outcome:      engine.OutcomeFailed,
			FailureClass: engine.FailureSourceDrift,
			Err:          transferfault.Wrap(sourceChangedFault, errors.New("source revision changed")),
			CleanupError: context.DeadlineExceeded,
			CleanupClass: engine.FailureLocal,
			Value: engine.ReceiveResult{
				Operation:   opID,
				Destination: filepath.Join(destRoot, "photo.jpg"),
				Recovery: engine.ReceiveRecoveryOutcome{
					Retention:   engine.ReceiveRetentionDiscarded,
					Reason:      engine.ReceiveRecoveryTransferFailure,
					SourceDrift: engine.ReceiveSourceDriftExhausted,
				}.WithInspectionRequired(),
			},
		})
		snap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
			return len(s.Receives) == 1 && s.Receives[0].State == ReceiveTransferFailed
		})
		rx := snap.Receives[0]
		if rx.Continuation != ReceiveContinuationSourceChanged || rx.Error != nil ||
			rx.CleanupError == nil || rx.CleanupError.Code != "receive_cleanup_failed" ||
			rx.CleanupError.EngineCode != string(engine.FailureDeadline) ||
			rx.CanResume || rx.CanRedownload || rx.CanDiscard || !rx.CanDismiss {
			t.Fatalf("source-exhausted cleanup failure view = %+v", rx)
		}
		mu.Lock()
		gotLogs := sawCleanupStateLogs
		mu.Unlock()
		if gotLogs == 0 {
			t.Fatalf("expected host.receive_state log to record cleanup_error_code")
		}
	})

	t.Run("source exhausted preserves distinct contract failure in Error", func(t *testing.T) {
		task := newFakeReceiveTask(engine.TaskID("rx-src-contract"), filepath.Join(destRoot, "photo.jpg"))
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
			OperationID: "dl-src-contract",
			Receive:     &ReceiveInput{URL: fullURL, Destination: destRoot, SelectionMode: "all"},
		}); res.Error != nil {
			t.Fatalf("download: %+v", res.Error)
		}
		task.finish(engine.TaskResult[engine.ReceiveResult]{
			Outcome:      engine.OutcomeFailed,
			FailureClass: engine.FailureLocal,
			Err:          transferfault.Wrap(outputContractFault, errors.New("retirement contract violation")),
			Value: engine.ReceiveResult{
				Destination: filepath.Join(destRoot, "photo.jpg"),
				Recovery: engine.ReceiveRecoveryOutcome{
					Retention:   engine.ReceiveRetentionNone,
					Reason:      engine.ReceiveRecoveryContractFailure,
					SourceDrift: engine.ReceiveSourceDriftExhausted,
				},
			},
		})
		snap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
			return len(s.Receives) == 1 && s.Receives[0].State == ReceiveTransferFailed
		})
		rx := snap.Receives[0]
		if rx.Continuation != ReceiveContinuationSourceChanged || rx.Error == nil || rx.CleanupError != nil {
			t.Fatalf("source-exhausted contract view = %+v, want primary contract Error preserved", rx)
		}
		encoded, marshalErr := json.Marshal(rx)
		if marshalErr != nil {
			t.Fatalf("marshal ReceiveView: %v", marshalErr)
		}
		if strings.Contains(string(encoded), "cleanup_error") || strings.Contains(string(encoded), "cleanup_scope") {
			t.Fatalf("expected cleanup_error and cleanup_scope omitted when nil, got %s", encoded)
		}
	})

	t.Run("manual discard and redownload clear stale output cleanup error and scope", func(t *testing.T) {
		var opID receivecontract.OperationID
		opID[0] = 0xda
		var (
			mu          sync.Mutex
			discardStep int
			startCalls  int
		)
		firstTask := newFakeReceiveTask(engine.TaskID("rx-reset-1"), filepath.Join(destRoot, "archive.bin"))
		secondTask := newFakeReceiveTask(engine.TaskID("rx-reset-2"), filepath.Join(destRoot, "archive.bin"))
		app := newApplication("sess", dependencies{
			defaultFrontend: "https://front.example",
			load:            func() (relayconfig.Config, error) { return configured(), nil },
			close:           func(context.Context) error { return nil },
			log:             func(string, any) {},
			startReceive: func(_ context.Context, _ engine.ReceiveRequest, _ receiveSessionHandle) (receiveTaskHandle, error) {
				mu.Lock()
				startCalls++
				call := startCalls
				mu.Unlock()
				if call == 1 {
					return firstTask, nil
				}
				return secondTask, nil
			},
			discardReceive: func(_ context.Context, _ string, id receivecontract.OperationID) (recovery.DiscardReport, error) {
				mu.Lock()
				discardStep++
				step := discardStep
				mu.Unlock()
				if step == 1 {
					return recovery.DiscardReport{}, recovery.ErrBusy
				}
				return recovery.DiscardReport{ID: id, Status: recovery.Discarded}, nil
			},
		})
		t.Cleanup(func() { _ = app.close() })

		if res := app.execute(Request{
			ID:          "1",
			Command:     "receive_download",
			OperationID: "dl-reset",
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
				Operation:   opID,
				Destination: filepath.Join(destRoot, "archive.bin"),
				Recovery: engine.ReceiveRecoveryOutcome{
					Retention: engine.ReceiveRetentionCheckpoints,
					Reason:    engine.ReceiveRecoveryTransferFailure,
				}.WithInspectionRequired(),
			},
		})
		waitSnapshotCondition(t, app, func(s Snapshot) bool {
			return len(s.Receives) == 1 && s.Receives[0].CleanupError != nil &&
				s.Receives[0].CleanupScope == receiveCleanupScopeOutput &&
				s.Receives[0].Attention == "" && s.Receives[0].CanRedownload && s.Receives[0].CanDiscard
		})

		// First manual discard fails with ErrBusy: stale CleanupError and CleanupScope clear
		// while safe discard-first Redownload stays available for the owned checkpoint.
		if res := app.execute(Request{ID: "2", Command: "receive_discard", OperationID: "dl-reset"}); res.Error != nil {
			t.Fatalf("manual discard: %+v", res.Error)
		}
		afterDiscard := waitSnapshotCondition(t, app, func(s Snapshot) bool {
			return len(s.Receives) == 1 && s.Receives[0].Error != nil && s.Receives[0].Error.Code == "discard_failed"
		})
		if afterDiscard.Receives[0].CleanupError != nil || afterDiscard.Receives[0].CleanupScope != "" ||
			!afterDiscard.Receives[0].CanRedownload || afterDiscard.Receives[0].Attention != "" {
			t.Fatalf("manual discard must clear stale CleanupError/CleanupScope and keep owned redownload, got %+v", afterDiscard.Receives[0])
		}

		// Redownload retires the retained checkpoint first, then starts fresh and completes cleanly.
		if res := app.execute(Request{ID: "3", Command: "receive_redownload", OperationID: "dl-reset"}); res.Error != nil {
			t.Fatalf("redownload: %+v", res.Error)
		}
		waitSnapshotCondition(t, app, func(s Snapshot) bool {
			mu.Lock()
			calls := startCalls
			mu.Unlock()
			return calls == 2 && len(s.Receives) == 1 && s.Receives[0].CanPause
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
		if done.Receives[0].Error != nil || done.Receives[0].CleanupError != nil || done.Receives[0].CleanupScope != "" {
			t.Fatalf("completed view must clear errors and cleanup_scope, got %+v", done.Receives[0])
		}
	})
}
