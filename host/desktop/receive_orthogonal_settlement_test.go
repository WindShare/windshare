package desktop

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"

	"github.com/windshare/windshare/core/transfer"
	transferfault "github.com/windshare/windshare/core/transfer/fault"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/output"
	"github.com/windshare/windshare/engine/recovery"
	"github.com/windshare/windshare/engine/relayconfig"
)

func TestReceiveOrthogonalRuntimeCleanupPreservesNativeStates(t *testing.T) {
	fullURL, _, _ := testReceiveLinks(t)
	destRoot := t.TempDir()
	treeSuccess, err := transfer.NewDirectTreeSettlement(transfer.DirectTreeSettlementSuccess)
	if err != nil {
		t.Fatal(err)
	}
	outputIO, err := transferfault.NewOutput(transferfault.ScopeOutputPause, transferfault.OutputStateIO)
	if err != nil {
		t.Fatal(err)
	}
	terminalTransport, err := transferfault.NewSession(transferfault.ScopeSessionTerminal, transferfault.SessionTransport)
	if err != nil {
		t.Fatal(err)
	}

	var opOmitted, opRetiredCompleted, opRetiredOmitted, opPartial, opCancelled, opStoppedRetired, opSourceExhaustedRetired receivecontract.OperationID
	opOmitted[0] = 0xe1
	opRetiredCompleted[0] = 0xe0
	opRetiredOmitted[0] = 0xe2
	opPartial[0] = 0xe3
	opCancelled[0] = 0xe4
	opStoppedRetired[0] = 0xe6
	opSourceExhaustedRetired[0] = 0xe7

	sourceOmittedRuntime, err := engine.SettleReceive(engine.ReceiveSettlementInput{
		Result: transfer.JobResult{
			Outcome:        transfer.DirectTreeOutcomeSuccess,
			Settlement:     treeSuccess,
			SucceededFiles: 2,
			Progress: transfer.ReceiveProgressSnapshot{
				Discovery:            transfer.DiscoveryComplete,
				CountersExact:        true,
				DiscoveredFiles:      2,
				DiscoveredBytes:      4_096,
				PublishedFiles:       2,
				PublishedBytes:       4_096,
				VerifiedBytes:        4_096,
				SourceOmittedEntries: 1,
				FileOutcomes:         transfer.FileOutcomeSummary{DownloadedFiles: 2},
			},
		},
		RuntimeCleanupError: errors.New("udp socket close failed"),
		Operation:           opOmitted,
		Destination:         filepath.Join(destRoot, "photos"),
		Retirement:          output.OperationRetired,
	})
	if err != nil {
		t.Fatal(err)
	}

	retiredCloseCompleted, err := engine.SettleReceive(engine.ReceiveSettlementInput{
		Result: transfer.JobResult{
			Outcome:           transfer.DirectTreeOutcomePaused,
			SettlementFailure: transferfault.Wrap(outputIO, errors.New("close dirLock failed")),
			SettlementFault:   outputIO,
			SucceededFiles:    2,
			Progress: transfer.ReceiveProgressSnapshot{
				Discovery:       transfer.DiscoveryComplete,
				CountersExact:   true,
				DiscoveredFiles: 2,
				DiscoveredBytes: 4_096,
				PublishedFiles:  2,
				PublishedBytes:  4_096,
				VerifiedBytes:   4_096,
				FileOutcomes:    transfer.FileOutcomeSummary{DownloadedFiles: 2},
			},
		},
		Operation:   opRetiredCompleted,
		Destination: filepath.Join(destRoot, "photos-retired-clean"),
		Retirement:  output.OperationRetired,
	})
	if err != nil {
		t.Fatal(err)
	}

	retiredCloseSourceOmitted, err := engine.SettleReceive(engine.ReceiveSettlementInput{
		Result: transfer.JobResult{
			Outcome:           transfer.DirectTreeOutcomePaused,
			SettlementFailure: transferfault.Wrap(outputIO, errors.New("close dirLock failed")),
			SettlementFault:   outputIO,
			SucceededFiles:    2,
			Progress: transfer.ReceiveProgressSnapshot{
				Discovery:            transfer.DiscoveryComplete,
				CountersExact:        true,
				DiscoveredFiles:      2,
				DiscoveredBytes:      4_096,
				PublishedFiles:       2,
				PublishedBytes:       4_096,
				VerifiedBytes:        4_096,
				SourceOmittedEntries: 1,
				FileOutcomes:         transfer.FileOutcomeSummary{DownloadedFiles: 2},
			},
		},
		Operation:   opRetiredOmitted,
		Destination: filepath.Join(destRoot, "photos-retired"),
		Retirement:  output.OperationRetired,
	})
	if err != nil {
		t.Fatal(err)
	}

	partialRuntime, err := engine.SettleReceive(engine.ReceiveSettlementInput{
		Result: transfer.JobResult{
			Outcome:          transfer.DirectTreeOutcomePartial,
			TerminationFault: terminalTransport,
			SucceededFiles:   1,
			Progress: transfer.ReceiveProgressSnapshot{
				Discovery:            transfer.DiscoveryComplete,
				CountersExact:        true,
				DiscoveredFiles:      2,
				DiscoveredBytes:      8_192,
				PublishedFiles:       1,
				PublishedBytes:       4_096,
				VerifiedBytes:        4_096,
				RestartReusableBytes: 4_096,
				FileOutcomes:         transfer.FileOutcomeSummary{DownloadedFiles: 1},
			},
		},
		RuntimeCleanupError: errors.New("udp socket close failed"),
		Operation:           opPartial,
		Destination:         filepath.Join(destRoot, "bundle"),
	})
	if err != nil {
		t.Fatal(err)
	}
	partialRuntime.Value.Recovery.Retention = engine.ReceiveRetentionCheckpoints

	cancelledRuntime := engine.TaskCompletion[engine.ReceiveResult]{
		Settlement: engine.TaskSettlement{
			Outcome:      engine.OutcomeCancelled,
			Err:          context.Canceled,
			CleanupError: errors.New("udp socket close failed"),
			CleanupClass: engine.FailureLocal,
		},
		Value: engine.ReceiveResult{
			Operation:    opCancelled,
			Destination:  filepath.Join(destRoot, "clip.mp4"),
			CleanupScope: engine.ReceiveCleanupRuntime,
			Recovery: engine.ReceiveRecoveryOutcome{
				Retention: engine.ReceiveRetentionCheckpoints,
				Reason:    engine.ReceiveRecoveryTransferFailure,
			},
		},
	}

	sourceDriftFault, err := transferfault.NewSource(transferfault.ScopeFileLocal, transferfault.SourceRevisionChanged)
	if err != nil {
		t.Fatal(err)
	}
	stoppedRetiredRuntime := engine.TaskCompletion[engine.ReceiveResult]{
		Settlement: engine.TaskSettlement{
			Outcome:      engine.OutcomeFailed,
			FailureClass: engine.FailureNetwork,
			Err:          engine.ReceiveFailure{Code: engine.ReceiveFailureShareStopped},
			CleanupError: transferfault.Wrap(outputIO, errors.New("close dirLock failed")),
			CleanupClass: engine.FailureLocal,
		},
		Value: engine.ReceiveResult{
			Operation:    opStoppedRetired,
			Destination:  filepath.Join(destRoot, "stopped-retired"),
			CleanupScope: engine.ReceiveCleanupRuntime,
			Transfer: transfer.JobResult{
				Progress: transfer.ReceiveProgressSnapshot{
					Discovery:       transfer.DiscoveryComplete,
					CountersExact:   true,
					DiscoveredFiles: 2,
					PublishedFiles:  1,
					PublishedBytes:  2_048,
				},
			},
			Recovery: engine.ReceiveRecoveryOutcome{
				Retention: engine.ReceiveRetentionDiscarded,
				Reason:    engine.ReceiveRecoveryTransferFailure,
				ShareStop: engine.ReceiveShareStopSender,
			},
		},
	}

	sourceExhaustedRetiredRuntime := engine.TaskCompletion[engine.ReceiveResult]{
		Settlement: engine.TaskSettlement{
			Outcome:      engine.OutcomePartial,
			FailureClass: engine.FailureSourceDrift,
			Err:          engine.ReceiveFailure{Fault: sourceDriftFault},
			CleanupError: transferfault.Wrap(outputIO, errors.New("close ctrlDir failed")),
			CleanupClass: engine.FailureLocal,
		},
		Value: engine.ReceiveResult{
			Operation:    opSourceExhaustedRetired,
			Destination:  filepath.Join(destRoot, "drift-retired"),
			CleanupScope: engine.ReceiveCleanupRuntime,
			Transfer: transfer.JobResult{
				Progress: transfer.ReceiveProgressSnapshot{
					Discovery:       transfer.DiscoveryComplete,
					CountersExact:   true,
					DiscoveredFiles: 2,
					PublishedFiles:  1,
					PublishedBytes:  2_048,
				},
			},
			Recovery: engine.ReceiveRecoveryOutcome{
				Retention:   engine.ReceiveRetentionDiscarded,
				Reason:      engine.ReceiveRecoveryTransferFailure,
				SourceDrift: engine.ReceiveSourceDriftExhausted,
			},
		},
	}

	cases := []struct {
		name               string
		completion         engine.TaskCompletion[engine.ReceiveResult]
		wantState          ReceiveTransferState
		wantPrimaryEngCode string
		wantCanResume      bool
		wantCanDiscard     bool
		wantCanDismiss     bool
	}{
		{
			name:               "source omitted with runtime teardown stays Partial",
			completion:         sourceOmittedRuntime,
			wantState:          ReceiveTransferPartial,
			wantPrimaryEngCode: string(engine.FailureSourceOmitted),
			wantCanResume:      false,
			wantCanDiscard:     false,
			wantCanDismiss:     true,
		},
		{
			name:           "post-retirement handle close without source omissions stays Completed",
			completion:     retiredCloseCompleted,
			wantState:      ReceiveTransferCompleted,
			wantCanResume:  false,
			wantCanDiscard: false,
			wantCanDismiss: true,
		},
		{
			name:               "post-retirement handle close with source omitted stays Partial",
			completion:         retiredCloseSourceOmitted,
			wantState:          ReceiveTransferPartial,
			wantPrimaryEngCode: string(engine.FailureSourceOmitted),
			wantCanResume:      false,
			wantCanDiscard:     false,
			wantCanDismiss:     true,
		},
		{
			name:               "partial transfer with runtime teardown stays Partial",
			completion:         partialRuntime,
			wantState:          ReceiveTransferPartial,
			wantPrimaryEngCode: string(engine.FailureSessionFailed),
			wantCanResume:      true,
			wantCanDiscard:     true,
			wantCanDismiss:     false,
		},
		{
			name:           "caller cancellation with runtime teardown stays Cancelled",
			completion:     cancelledRuntime,
			wantState:      ReceiveTransferCancelled,
			wantCanResume:  true,
			wantCanDiscard: true,
			wantCanDismiss: false,
		},
		{
			name:               "auto-retired share stopped with published files and trailing handle close stays Partial with runtime scope",
			completion:         stoppedRetiredRuntime,
			wantState:          ReceiveTransferPartial,
			wantPrimaryEngCode: string(engine.FailureShareStopped),
			wantCanResume:      false,
			wantCanDiscard:     false,
			wantCanDismiss:     true,
		},
		{
			name:           "auto-retired source exhausted with trailing handle close stays Partial with runtime scope",
			completion:     sourceExhaustedRetiredRuntime,
			wantState:      ReceiveTransferPartial,
			wantCanResume:  false,
			wantCanDiscard: false,
			wantCanDismiss: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if !tc.completion.Settlement.Valid() {
				t.Fatalf("fixture violates Settlement contract: %+v", tc.completion.Settlement)
			}
			task := newFakeReceiveTask(engine.TaskID("rx-ortho"), tc.completion.Value.Destination)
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
				OperationID: "dl-ortho",
				Receive:     &ReceiveInput{URL: fullURL, Destination: destRoot, SelectionMode: "all"},
			}); res.Error != nil {
				t.Fatalf("download: %+v", res.Error)
			}
			waitSnapshotCondition(t, app, func(s Snapshot) bool {
				return len(s.Receives) == 1 && s.Receives[0].CanPause
			})

			task.finish(engine.TaskResult[engine.ReceiveResult]{Completion: tc.completion})
			snap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
				return len(s.Receives) == 1 && s.Receives[0].State == tc.wantState
			})
			rx := snap.Receives[0]
			if tc.wantPrimaryEngCode == "" {
				if rx.Error != nil {
					t.Fatalf("Error = %+v, want nil", rx.Error)
				}
			} else if rx.Error == nil || rx.Error.EngineCode != tc.wantPrimaryEngCode {
				t.Fatalf("Error = %+v, want engine_code=%q", rx.Error, tc.wantPrimaryEngCode)
			}
			if rx.Attention != "" ||
				rx.CleanupError == nil || rx.CleanupError.Code != receiveTeardownFailedCode ||
				rx.CleanupScope != receiveCleanupScopeRuntime ||
				rx.CanResume != tc.wantCanResume ||
				rx.CanDiscard != tc.wantCanDiscard ||
				rx.CanDismiss != tc.wantCanDismiss {
				t.Fatalf("view = %+v", rx)
			}
			if tc.wantState == ReceiveTransferCompleted && (rx.CanRedownload || rx.RestartReusableBytes != 0) {
				t.Fatalf("completed post-retirement view must not advertise Redownload or reusable bytes: %+v", rx)
			}
		})
	}
}

func TestReceiveOutcomeSuccessFailsClosedOnOutputInspectionOrCleanupPending(t *testing.T) {
	fullURL, _, _ := testReceiveLinks(t)
	destRoot := t.TempDir()
	var opID receivecontract.OperationID
	opID[0] = 0xe5

	cases := []struct {
		name              string
		result            engine.TaskResult[engine.ReceiveResult]
		wantAttention     string
		wantCleanupCode   string
		wantCanRedownload bool
	}{
		{
			name: "OutcomeSuccess with output cleanup error fails closed",
			result: engine.TaskResult[engine.ReceiveResult]{
				Completion: engine.TaskCompletion[engine.ReceiveResult]{
					Settlement: engine.TaskSettlement{
						Outcome:      engine.OutcomeSuccess,
						CleanupError: errors.New("authority close failed"),
						CleanupClass: engine.FailureLocal,
					},
					Value: engine.ReceiveResult{
						Operation:    opID,
						Destination:  filepath.Join(destRoot, "done.bin"),
						CleanupScope: engine.ReceiveCleanupOutput,
						Recovery: engine.ReceiveRecoveryOutcome{
							Retention: engine.ReceiveRetentionCheckpoints,
							Reason:    engine.ReceiveRecoveryTransferCompleted,
						}.WithInspectionRequired(),
					},
				},
			},
			wantCleanupCode:   receiveCleanupFailedCode,
			wantCanRedownload: true,
		},
		{
			name: "OutcomeSuccess with cleanup_pending fails closed",
			result: engine.TaskResult[engine.ReceiveResult]{
				Completion: engine.TaskCompletion[engine.ReceiveResult]{
					Settlement: engine.TaskSettlement{
						Outcome:      engine.OutcomeSuccess,
						CleanupError: errors.New("sharing violation"),
						CleanupClass: engine.FailureLocal,
					},
					Value: engine.ReceiveResult{
						Operation:    opID,
						Destination:  filepath.Join(destRoot, "done.bin"),
						CleanupScope: engine.ReceiveCleanupRuntime,
						Recovery: engine.ReceiveRecoveryOutcome{
							Retention: engine.ReceiveRetentionCleanupPending,
							Reason:    engine.ReceiveRecoveryTransferCompleted,
						},
					},
				},
			},
			wantAttention:     receiveAttentionCleanupPending,
			wantCleanupCode:   receiveDiscardCleanupPendingCode,
			wantCanRedownload: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			task := newFakeReceiveTask(engine.TaskID("rx-fail-closed"), filepath.Join(destRoot, "done.bin"))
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
				OperationID: "dl-fail-closed",
				Receive:     &ReceiveInput{URL: fullURL, Destination: destRoot, SelectionMode: "all"},
			}); res.Error != nil {
				t.Fatalf("download: %+v", res.Error)
			}
			waitSnapshotCondition(t, app, func(s Snapshot) bool {
				return len(s.Receives) == 1 && s.Receives[0].CanPause
			})

			task.finish(tc.result)
			snap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
				return len(s.Receives) == 1 && s.Receives[0].State == ReceiveTransferFailed
			})
			rx := snap.Receives[0]
			if rx.Attention != tc.wantAttention ||
				rx.CleanupError == nil || rx.CleanupError.Code != tc.wantCleanupCode ||
				rx.CleanupScope != receiveCleanupScopeOutput ||
				rx.CanResume || rx.CanRedownload != tc.wantCanRedownload || !rx.CanDiscard {
				t.Fatalf("fail-closed view = %+v", rx)
			}
		})
	}
}

func TestReceiveAttentionSyncClearsStaleRuntimeCleanupError(t *testing.T) {
	fullURL, _, _ := testReceiveLinks(t)
	destRoot := t.TempDir()
	outputNoSpace, err := transferfault.NewOutput(transferfault.ScopeOutputPause, transferfault.OutputNoSpace)
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name          string
		primaryErr    error
		diskState     recovery.OperationState
		diskAttention recovery.AttentionReason
		wantAttention string
		wantHasErr    bool
	}{
		{
			name:          "destination-ownership-unknown clears stale runtime teardown warning",
			diskState:     recovery.OperationNeedsAttention,
			diskAttention: recovery.AttentionDestination,
			wantAttention: string(recovery.AttentionDestination),
		},
		{
			name:          "cleanup_pending clears stale runtime teardown warning while preserving primary fault",
			primaryErr:    transferfault.Wrap(outputNoSpace, errors.New("disk full")),
			diskState:     recovery.OperationCleanupPending,
			diskAttention: recovery.AttentionCleanup,
			wantAttention: receiveAttentionCleanupPending,
			wantHasErr:    true,
		},
	}

	for idx, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var opID, sentinelID receivecontract.OperationID
			opID[0] = byte(0xe6 + idx)
			sentinelID[0] = byte(0xf6 + idx)

			var (
				mu        sync.Mutex
				scanPhase int
			)
			task := newFakeReceiveTask(engine.TaskID("rx-stale-rt"), filepath.Join(destRoot, "archive.bin"))
			app := newApplication("sess", dependencies{
				defaultFrontend: "https://front.example",
				load:            func() (relayconfig.Config, error) { return configured(), nil },
				close:           func(context.Context) error { return nil },
				log:             func(string, any) {},
				startReceive: func(_ context.Context, _ engine.ReceiveRequest, _ receiveSessionHandle) (receiveTaskHandle, error) {
					return task, nil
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
							{ID: opID, State: tc.diskState, Attention: tc.diskAttention},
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
			if res := app.execute(Request{
				ID:          "1",
				Command:     "receive_download",
				OperationID: "dl-stale-rt",
				Receive:     &ReceiveInput{URL: fullURL, Destination: destRoot, SelectionMode: "all"},
			}); res.Error != nil {
				t.Fatalf("download: %+v", res.Error)
			}
			waitSnapshotCondition(t, app, func(s Snapshot) bool {
				return len(s.Receives) == 1 && s.Receives[0].CanPause
			})
			if tc.primaryErr == nil {
				if res := app.execute(Request{ID: "2", Command: "receive_pause", OperationID: "dl-stale-rt"}); res.Error != nil {
					t.Fatalf("pause: %+v", res.Error)
				}
				waitSnapshotCondition(t, app, func(s Snapshot) bool {
					return len(s.Receives) == 1 && s.Receives[0].State == ReceiveTransferPausing
				})
			}

			settlement := engine.TaskSettlement{
				Outcome:      engine.OutcomePaused,
				FailureClass: engine.FailureLocal,
				Err:          tc.primaryErr,
				CleanupError: errors.New("udp socket close failed"),
				CleanupClass: engine.FailureLocal,
			}
			if tc.primaryErr == nil {
				settlement.Err = context.Canceled
			}
			task.finish(engine.TaskResult[engine.ReceiveResult]{
				Completion: engine.TaskCompletion[engine.ReceiveResult]{
					Settlement: settlement,
					Value: engine.ReceiveResult{
						Operation:    opID,
						Destination:  filepath.Join(destRoot, "archive.bin"),
						CleanupScope: engine.ReceiveCleanupRuntime,
						Recovery: engine.ReceiveRecoveryOutcome{
							Retention: engine.ReceiveRetentionCheckpoints,
							Reason:    engine.ReceiveRecoveryTransferFailure,
						},
					},
				},
			})
			waitSnapshotCondition(t, app, func(s Snapshot) bool {
				return len(s.Receives) == 1 &&
					s.Receives[0].State == ReceiveTransferPaused &&
					s.Receives[0].CleanupScope == receiveCleanupScopeRuntime
			})

			mu.Lock()
			scanPhase = 1
			mu.Unlock()
			if res := app.execute(Request{
				ID:      "3",
				Command: "receive_refresh_retained",
				Receive: &ReceiveInput{Destination: destRoot},
			}); res.Error != nil {
				t.Fatalf("second refresh retained: %+v", res.Error)
			}
			snap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
				for _, r := range s.Receives {
					if r.OperationID == retainedViewID(sentinelID) {
						return true
					}
				}
				return false
			})
			var rx ReceiveView
			for _, r := range snap.Receives {
				if r.OperationID == "dl-stale-rt" {
					rx = r
				}
			}
			if rx.State != ReceiveTransferFailed || rx.Attention != tc.wantAttention ||
				(rx.Error != nil) != tc.wantHasErr ||
				rx.CleanupError != nil || rx.CleanupScope != "" ||
				rx.CanResume || rx.CanRedownload || !rx.CanDiscard {
				t.Fatalf("post-attention view = %+v, want stale runtime cleanup cleared", rx)
			}
		})
	}
}

func TestReceiveInspectionClearPreservesExplicitDiscardFailedError(t *testing.T) {
	fullURL, _, _ := testReceiveLinks(t)
	destRoot := t.TempDir()
	var opID, sentinelID receivecontract.OperationID
	opID[0] = 0xec
	sentinelID[0] = 0xed

	var (
		mu        sync.Mutex
		scanPhase int
	)
	task := newFakeReceiveTask(engine.TaskID("rx-inspect-discard"), filepath.Join(destRoot, "archive.bin"))
	app := newApplication("sess", dependencies{
		defaultFrontend: "https://front.example",
		load:            func() (relayconfig.Config, error) { return configured(), nil },
		close:           func(context.Context) error { return nil },
		log:             func(string, any) {},
		startReceive: func(_ context.Context, _ engine.ReceiveRequest, _ receiveSessionHandle) (receiveTaskHandle, error) {
			return task, nil
		},
		discardReceive: func(_ context.Context, _ string, _ receivecontract.OperationID) (recovery.DiscardReport, error) {
			mu.Lock()
			scanPhase = 1
			mu.Unlock()
			return recovery.DiscardReport{}, recovery.ErrBusy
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
					{
						ID:    opID,
						State: recovery.OperationResumable,
						Retained: &recovery.RetainedMetadata{
							DestinationName: "archive.bin",
							EntryKind:       recovery.OperationKindFile,
							StagedBytes:     4_096,
						},
					},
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
	if res := app.execute(Request{
		ID:          "1",
		Command:     "receive_download",
		OperationID: "dl-inspect-discard",
		Receive:     &ReceiveInput{URL: fullURL, Destination: destRoot, SelectionMode: "all"},
	}); res.Error != nil {
		t.Fatalf("download: %+v", res.Error)
	}
	waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return len(s.Receives) == 1 && s.Receives[0].CanPause
	})

	// Settle with retryable in-memory inspection (Authority.Close failed).
	task.finish(engine.TaskResult[engine.ReceiveResult]{
		Completion: engine.TaskCompletion[engine.ReceiveResult]{
			Settlement: engine.TaskSettlement{
				Outcome:      engine.OutcomeFailed,
				FailureClass: engine.FailureLocal,
				CleanupError: errors.New("authority close failed"),
				CleanupClass: engine.FailureLocal,
			},
			Value: engine.ReceiveResult{
				Operation:    opID,
				Destination:  filepath.Join(destRoot, "archive.bin"),
				CleanupScope: engine.ReceiveCleanupOutput,
				Recovery: engine.ReceiveRecoveryOutcome{
					Retention: engine.ReceiveRetentionCheckpoints,
					Reason:    engine.ReceiveRecoveryTransferFailure,
				}.WithInspectionRequired(),
			},
		},
	})
	waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return len(s.Receives) == 1 && s.Receives[0].State == ReceiveTransferFailed &&
			!s.Receives[0].CanResume && s.Receives[0].CanRedownload
	})

	// User triggers Redownload whose pre-discard fails with ErrBusy, immediately
	// followed by a retained disk scan confirming the checkpoint is idle and healthy.
	if res := app.execute(Request{ID: "2", Command: "receive_redownload", OperationID: "dl-inspect-discard"}); res.Error != nil {
		t.Fatalf("redownload: %+v", res.Error)
	}
	snap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		for _, r := range s.Receives {
			if r.OperationID == retainedViewID(sentinelID) {
				return true
			}
		}
		return false
	})
	var rx ReceiveView
	for _, r := range snap.Receives {
		if r.OperationID == "dl-inspect-discard" {
			rx = r
		}
	}
	if rx.State != ReceiveTransferFailed || rx.Error != nil ||
		rx.CleanupError == nil || rx.CleanupError.Code != receiveDiscardFailedCode ||
		rx.CleanupScope != receiveCleanupScopeOutput ||
		!rx.CanResume || !rx.CanRedownload || !rx.CanDiscard {
		t.Fatalf("post-scan view after discard_failed = %+v, want discard_failed preserved while unlocking Resume", rx)
	}
}
