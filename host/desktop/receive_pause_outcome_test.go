package desktop

import (
	"context"
	"errors"
	"path/filepath"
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
		wantErr           bool
		wantCanResume     bool
		wantCanRedownload bool
		wantCanDiscard    bool
		wantCanDismiss    bool
		wantItemFailures  int
		wantBlockedLog    bool
	}{
		{
			name: "cleanup error without cleanup_pending",
			result: engine.TaskResult[engine.ReceiveResult]{
				Outcome:      engine.OutcomeFailed,
				FailureClass: engine.FailureLocal,
				Err:          errors.New("authority close failed"),
				CleanupError: errors.New("authority close failed"),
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
			wantErr:           true,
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
			wantErr:           true,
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
			wantErr:           true,
			wantCanResume:     false,
			wantCanRedownload: false,
			wantCanDiscard:    false,
			wantCanDismiss:    true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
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
				(rx.Error != nil) != tc.wantErr ||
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
	if rx.Continuation != ReceiveContinuationReady || rx.Attention != "" || rx.Error == nil ||
		rx.CanResume || rx.CanRedownload || rx.CanDiscard || !rx.CanDismiss {
		t.Fatalf("retired trailing close view = %+v, want Failed + dismissible without cleanup_pending", rx)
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
				CleanupError: context.DeadlineExceeded,
				Operation:    opID,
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
				ReplacementError: &relayv2.RelayError{Code: v2.ErrorAccessDenied},
				CleanupError:     context.DeadlineExceeded,
				Operation:        opID,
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
			if rx.Error == nil || rx.Error.EngineCode != string(tc.wantEngineCode) ||
				rx.CanResume || !rx.CanRedownload || !rx.CanDiscard {
				t.Fatalf("view = %+v, want EngineCode=%q with inspection-gated resume", rx, tc.wantEngineCode)
			}
		})
	}
}
