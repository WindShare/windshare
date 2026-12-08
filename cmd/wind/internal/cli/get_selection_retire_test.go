package cli

import (
	"errors"
	"fmt"
	"testing"

	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/core/transfer"
	transferfault "github.com/windshare/windshare/core/transfer/fault"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/output"
)

func TestMissingSelectionAutoRetireReporting(t *testing.T) {
	partial, err := transfer.NewDirectTreeSettlement(transfer.DirectTreeSettlementPartial)
	if err != nil {
		t.Fatal(err)
	}
	finishedJob := transfer.JobResult{
		Outcome:                    transfer.DirectTreeOutcomePartial,
		Settlement:                 partial,
		SelectionFailureReason:     transfer.SelectionFailureTargetMissing,
		SelectionResolutionFailure: transfer.ErrSelectionTargetMissing,
		MissingSelectionPaths:      []string{"src/nope"},
		SucceededFiles:             1,
		Progress: transfer.ReceiveProgressSnapshot{
			Discovery:          transfer.DiscoveryComplete,
			CountersExact:      true,
			DiscoveredFiles:    1,
			DiscoveredBytes:    128,
			PublishedFiles:     1,
			PublishedBytes:     128,
			VerifiedBytes:      128,
			NewlyVerifiedBytes: 128,
			FileOutcomes:       transfer.FileOutcomeSummary{DownloadedFiles: 1},
		},
	}
	selection := receiveSelection{
		paths: []string{"src/a", "src/nope"},
		typed: []string{"src/a", "src/nope"},
	}

	t.Run("retired finished selection reports missing paths without discard or saved-partials noise", func(t *testing.T) {
		operation, jobID := newGetReportingIDs(t)
		outDir := t.TempDir()
		app, stderr := newSourceDriftReportingApp(t)
		runtime, err := app.newCommandRuntime(commandGet, observationOptions{})
		if err != nil {
			t.Fatal(err)
		}
		settled, err := engine.SettleReceive(engine.ReceiveSettlementInput{
			Result:      finishedJob,
			Destination: outDir,
			Operation:   operation,
			Job:         jobID,
		})
		if err != nil {
			t.Fatal(err)
		}
		settled.Value.Recovery.Retention = engine.ReceiveRetentionNone
		code := app.reportEngineReceive(settled, receiveReportContext{
			selection:       selection,
			outputDirectory: outDir,
		}, runtime, nil)
		runtime.Close()
		if code != ExitUsage {
			t.Fatalf("exit=%d want=%d stderr=%q", code, ExitUsage, stderr.String())
		}
		assertContainsAndExcludes(t, stderr.String(), []string{
			"Not found in this share:",
			`--only "src/nope"`,
			"Correct --only and run wind get with the intended selection.",
			"Download finished partially",
		}, []string{
			"Saved partials",
			"Unfinished owned output was discarded",
			"wind resume",
		})
	})

	t.Run("failed auto-retire keeps missing paths alongside cleanup-pending instructions", func(t *testing.T) {
		operation, jobID := newGetReportingIDs(t)
		outDir := t.TempDir()
		app, stderr := newSourceDriftReportingApp(t)
		runtime, err := app.newCommandRuntime(commandGet, observationOptions{})
		if err != nil {
			t.Fatal(err)
		}
		cleanupErr := errors.New("remove scratch failed")
		completion := engine.TaskCompletion[engine.ReceiveResult]{
			Outcome:      engine.OutcomeFailed,
			FailureClass: engine.FailureLocal,
			Err:          cleanupErr,
			CleanupError: cleanupErr,
			Value: engine.ReceiveResult{
				Operation:             operation,
				Job:                   jobID,
				Destination:           outDir,
				Transfer:              finishedJob,
				MissingSelectionPaths: []string{"src/nope"},
				Recovery: engine.ReceiveRecoveryOutcome{
					Retention: engine.ReceiveRetentionCleanupPending,
					Reason:    engine.ReceiveRecoverySelectionMissing,
				},
			},
		}
		code := app.reportEngineReceive(completion, receiveReportContext{
			selection:       selection,
			outputDirectory: outDir,
		}, runtime, nil)
		runtime.Close()
		if code != ExitFailure {
			t.Fatalf("exit=%d want=%d stderr=%q", code, ExitFailure, stderr.String())
		}
		assertContainsAndExcludes(t, stderr.String(), []string{
			"Not found in this share:",
			`--only "src/nope"`,
			"Unfinished output cleanup did not finish. Inspect the reported failure before removing saved progress.",
			fmt.Sprintf("%x", operation.Bytes()),
			"wind resume list",
			"wind resume discard",
		}, []string{
			"Saved partials",
			"before retrying",
			"wind resume retry",
		})
	})

	t.Run("unfinished selection stopped by sender keeps discard notice and missing paths", func(t *testing.T) {
		operation, jobID := newGetReportingIDs(t)
		outDir := t.TempDir()
		app, stderr := newSourceDriftReportingApp(t)
		runtime, err := app.newCommandRuntime(commandGet, observationOptions{})
		if err != nil {
			t.Fatal(err)
		}
		unfinished := finishedJob
		unfinished.Progress.DiscoveredFiles = 2
		unfinished.Progress.DiscoveredBytes = 256
		unfinished.Progress.FileOutcomes.PausedFiles = 1
		settled, err := engine.SettleReceive(engine.ReceiveSettlementInput{
			Result:       unfinished,
			RuntimeError: testPeerStoppedError(t),
			Destination:  outDir,
			Operation:    operation,
			Job:          jobID,
		})
		if err != nil {
			t.Fatal(err)
		}
		settled.Value.Recovery.Retention = engine.ReceiveRetentionDiscarded
		code := app.reportEngineReceive(settled, receiveReportContext{
			selection:       selection,
			outputDirectory: outDir,
		}, runtime, nil)
		runtime.Close()
		if code != ExitUsage {
			t.Fatalf("exit=%d want=%d stderr=%q", code, ExitUsage, stderr.String())
		}
		assertContainsAndExcludes(t, stderr.String(), []string{
			"Unfinished owned output was discarded; completed files were kept.",
			"Not found in this share:",
			`--only "src/nope"`,
			"Download stopped",
		}, []string{
			"Saved partials",
			"wind resume",
		})
	})

	t.Run("finished selection with post-retire authority close failure avoids discard and retry claims", func(t *testing.T) {
		closeErr := errors.New("authority close failed")
		for _, tc := range []struct {
			name    string
			missing []string
			present []string
			absent  []string
		}{
			{
				name:    "path selection",
				missing: []string{"src/nope"},
				present: []string{
					"Not found in this share:",
					`--only "src/nope"`,
					"Inspect the reported failure.",
				},
				absent: []string{
					"Unfinished owned output was discarded",
					"Saved partials",
					"before retrying",
					"before removing saved progress",
					"wind resume",
				},
			},
			{
				name:    "opaque node-ID selection",
				missing: nil,
				present: []string{
					"Inspect the reported failure.",
				},
				absent: []string{
					"Not found in this share:",
					"Unfinished owned output was discarded",
					"Saved partials",
					"before retrying",
					"before removing saved progress",
					"wind resume",
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				operation, jobID := newGetReportingIDs(t)
				outDir := t.TempDir()
				app, stderr := newSourceDriftReportingApp(t)
				runtime, err := app.newCommandRuntime(commandGet, observationOptions{})
				if err != nil {
					t.Fatal(err)
				}
				job := finishedJob
				job.MissingSelectionPaths = tc.missing
				completion := engine.TaskCompletion[engine.ReceiveResult]{
					Outcome:      engine.OutcomeFailed,
					FailureClass: engine.FailureLocal,
					Err:          closeErr,
					CleanupError: closeErr,
					Value: engine.ReceiveResult{
						Operation:             operation,
						Job:                   jobID,
						Destination:           outDir,
						Transfer:              job,
						MissingSelectionPaths: tc.missing,
						Recovery: engine.ReceiveRecoveryOutcome{
							Retention: engine.ReceiveRetentionNone,
							Reason:    engine.ReceiveRecoverySelectionMissing,
						}.WithInspectionRequired(),
					},
				}
				code := app.reportEngineReceive(completion, receiveReportContext{
					selection:       selection,
					outputDirectory: outDir,
				}, runtime, nil)
				runtime.Close()
				if code != ExitFailure {
					t.Fatalf("exit=%d want=%d stderr=%q", code, ExitFailure, stderr.String())
				}
				assertContainsAndExcludes(t, stderr.String(), tc.present, tc.absent)
			})
		}
	})

	t.Run("non-retryable terminal outcomes with post-completion close failure avoid retry claims", func(t *testing.T) {
		closeErr := errors.New("authority close failed")
		for _, tc := range []struct {
			name   string
			reason engine.ReceiveRecoveryReason
		}{
			{name: "completed transfer", reason: engine.ReceiveRecoveryCompleted},
			{name: "source omitted", reason: engine.ReceiveRecoverySourceOmitted},
			{name: "invalid request", reason: engine.ReceiveRecoveryInvalidRequest},
			{name: "contract failure", reason: engine.ReceiveRecoveryContractFailure},
		} {
			t.Run(tc.name, func(t *testing.T) {
				operation, jobID := newGetReportingIDs(t)
				outDir := t.TempDir()
				app, stderr := newSourceDriftReportingApp(t)
				runtime, err := app.newCommandRuntime(commandGet, observationOptions{})
				if err != nil {
					t.Fatal(err)
				}
				completion := engine.TaskCompletion[engine.ReceiveResult]{
					Outcome:      engine.OutcomeFailed,
					FailureClass: engine.FailureLocal,
					Err:          closeErr,
					CleanupError: closeErr,
					Value: engine.ReceiveResult{
						Operation:   operation,
						Job:         jobID,
						Destination: outDir,
						Transfer:    finishedJob,
						Recovery: engine.ReceiveRecoveryOutcome{
							Retention: engine.ReceiveRetentionNone,
							Reason:    tc.reason,
						}.WithInspectionRequired(),
					},
				}
				code := app.reportEngineReceive(completion, receiveReportContext{
					outputDirectory: outDir,
				}, runtime, nil)
				runtime.Close()
				if code != ExitFailure {
					t.Fatalf("exit=%d want=%d stderr=%q", code, ExitFailure, stderr.String())
				}
				assertContainsAndExcludes(t, stderr.String(), []string{
					"Inspect the reported failure.",
				}, []string{
					"before retrying",
					"before removing saved progress",
					"Unfinished owned output was discarded",
					"Saved partials",
					"wind resume",
				})
			})
		}
	})

	t.Run("discarded output with post-retire close failure omits saved-progress removal and retry claims", func(t *testing.T) {
		closeErr := errors.New("authority close failed")
		for _, tc := range []struct {
			name    string
			rec     engine.ReceiveRecoveryOutcome
			missing []string
			present []string
		}{
			{
				name: "share stopped",
				rec: engine.ReceiveRecoveryOutcome{
					Retention: engine.ReceiveRetentionDiscarded,
					Reason:    engine.ReceiveRecoverySelectionMissing,
					ShareStop: engine.ReceiveShareStopSender,
				}.WithInspectionRequired(),
				missing: []string{"src/nope"},
				present: []string{
					"Unfinished owned output was discarded; completed files were kept.",
					"Not found in this share:",
					`--only "src/nope"`,
					"The share has stopped. Inspect the reported failure.",
				},
			},
			{
				name: "source exhausted",
				rec: engine.ReceiveRecoveryOutcome{
					Retention:   engine.ReceiveRetentionDiscarded,
					Reason:      engine.ReceiveRecoveryTransferFailure,
					SourceDrift: engine.ReceiveSourceDriftExhausted,
				}.WithInspectionRequired(),
				present: []string{
					"Unfinished owned output was discarded; completed files were kept.",
					changedSourceGuidance,
					"Inspect the reported failure.",
				},
			},
			{
				name: "interactive discard",
				rec: engine.ReceiveRecoveryOutcome{
					Retention: engine.ReceiveRetentionDiscarded,
					Reason:    engine.ReceiveRecoveryTransferFailure,
				}.WithInspectionRequired(),
				present: []string{
					"Unfinished owned output was discarded; completed files were kept.",
					"Inspect the reported failure.",
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				operation, jobID := newGetReportingIDs(t)
				outDir := t.TempDir()
				app, stderr := newSourceDriftReportingApp(t)
				runtime, err := app.newCommandRuntime(commandGet, observationOptions{})
				if err != nil {
					t.Fatal(err)
				}
				completion := engine.TaskCompletion[engine.ReceiveResult]{
					Outcome:      engine.OutcomeFailed,
					FailureClass: engine.FailureLocal,
					Err:          closeErr,
					CleanupError: closeErr,
					Value: engine.ReceiveResult{
						Operation:             operation,
						Job:                   jobID,
						Destination:           outDir,
						Transfer:              finishedJob,
						MissingSelectionPaths: tc.missing,
						Recovery:              tc.rec,
					},
				}
				code := app.reportEngineReceive(completion, receiveReportContext{
					selection:       selection,
					outputDirectory: outDir,
				}, runtime, nil)
				runtime.Close()
				if code != ExitFailure {
					t.Fatalf("exit=%d want=%d stderr=%q", code, ExitFailure, stderr.String())
				}
				assertContainsAndExcludes(t, stderr.String(), tc.present, []string{
					"before removing saved progress",
					"before retrying",
					"Saved partials",
					"wind resume",
				})
			})
		}
	})

	t.Run("finished selection with teardown cleanup error reports retained operation cleanup", func(t *testing.T) {
		operation, jobID := newGetReportingIDs(t)
		outDir := t.TempDir()
		app, stderr := newSourceDriftReportingApp(t)
		runtime, err := app.newCommandRuntime(commandGet, observationOptions{})
		if err != nil {
			t.Fatal(err)
		}
		settled, err := engine.SettleReceive(engine.ReceiveSettlementInput{
			Result:       finishedJob,
			CleanupError: errors.New("teardown cleanup failed"),
			Destination:  outDir,
			Operation:    operation,
			Job:          jobID,
		})
		if err != nil {
			t.Fatal(err)
		}
		// Mirror settleRetainedOutput skipping auto-retire when NeedsInspection() is true.
		settled.Value.Recovery.Retention = engine.ReceiveRetentionCheckpoints
		code := app.reportEngineReceive(settled, receiveReportContext{
			selection:       selection,
			outputDirectory: outDir,
		}, runtime, nil)
		runtime.Close()
		if code != ExitFailure {
			t.Fatalf("exit=%d want=%d stderr=%q", code, ExitFailure, stderr.String())
		}
		assertContainsAndExcludes(t, stderr.String(), []string{
			"Not found in this share:",
			`--only "src/nope"`,
			"Inspect the reported failure.",
			fmt.Sprintf("Look for operation ID %x in: wind resume list -o", operation.Bytes()),
			"wind resume discard -o",
		}, []string{
			"Saved partials",
			"before retrying",
			"wind resume retry",
			"Unfinished owned output was discarded",
		})
	})

	t.Run("unfinished mixed selection with retained checkpoints reports cleanup commands without saved partials", func(t *testing.T) {
		operation, jobID := newGetReportingIDs(t)
		outDir := t.TempDir()
		app, stderr := newSourceDriftReportingApp(t)
		runtime, err := app.newCommandRuntime(commandGet, observationOptions{})
		if err != nil {
			t.Fatal(err)
		}
		unfinished := finishedJob
		unfinished.Progress.DiscoveredFiles = 2
		unfinished.Progress.DiscoveredBytes = 256
		unfinished.Progress.RestartReusableBytes = 64
		unfinished.Progress.FileOutcomes.PausedFiles = 1
		settled, err := engine.SettleReceive(engine.ReceiveSettlementInput{
			Result:      unfinished,
			Destination: outDir,
			Operation:   operation,
			Job:         jobID,
		})
		if err != nil {
			t.Fatal(err)
		}
		settled.Value.Recovery.Retention = engine.ReceiveRetentionCheckpoints
		code := app.reportEngineReceive(settled, receiveReportContext{
			selection:       selection,
			outputDirectory: outDir,
		}, runtime, nil)
		runtime.Close()
		if code != ExitUsage {
			t.Fatalf("exit=%d want=%d stderr=%q", code, ExitUsage, stderr.String())
		}
		assertContainsAndExcludes(t, stderr.String(), []string{
			"Not found in this share:",
			`--only "src/nope"`,
			"Correct --only and run wind get with the intended selection.",
			fmt.Sprintf("Look for operation ID %x in: wind resume list -o", operation.Bytes()),
			"wind resume discard -o",
		}, []string{
			"Saved partials",
			"wind resume retry",
			"Unfinished owned output was discarded",
		})
	})

	t.Run("invalid request with retained checkpoints reports cleanup commands without saved partials", func(t *testing.T) {
		operation, jobID := newGetReportingIDs(t)
		outDir := t.TempDir()
		app, stderr := newSourceDriftReportingApp(t)
		runtime, err := app.newCommandRuntime(commandGet, observationOptions{})
		if err != nil {
			t.Fatal(err)
		}
		completion := engine.TaskCompletion[engine.ReceiveResult]{
			Outcome:      engine.OutcomeFailed,
			FailureClass: engine.FailureUsage,
			Err:          engine.ReceiveFailure{Code: engine.ReceiveFailureInvalidInput},
			Value: engine.ReceiveResult{
				Operation:   operation,
				Job:         jobID,
				Destination: outDir,
				Transfer: transfer.JobResult{
					Outcome: transfer.DirectTreeOutcomePaused,
					Progress: transfer.ReceiveProgressSnapshot{
						Discovery:            transfer.DiscoveryComplete,
						CountersExact:        true,
						RestartReusableBytes: 512,
					},
				},
				Recovery: engine.ReceiveRecoveryOutcome{
					Retention: engine.ReceiveRetentionCheckpoints,
					Reason:    engine.ReceiveRecoveryInvalidRequest,
				},
			},
		}
		code := app.reportEngineReceive(completion, receiveReportContext{
			outputDirectory: outDir,
		}, runtime, nil)
		runtime.Close()
		if code != ExitUsage {
			t.Fatalf("exit=%d want=%d stderr=%q", code, ExitUsage, stderr.String())
		}
		assertContainsAndExcludes(t, stderr.String(), []string{
			"Correct the request before starting another download.",
			fmt.Sprintf("Look for operation ID %x in: wind resume list -o", operation.Bytes()),
			"wind resume discard -o",
		}, []string{
			"Saved partials",
			"wind resume retry",
		})
	})
}

func TestNeedsInspectionWithRetainedCheckpointsReportsCleanupCommands(t *testing.T) {
	operation, jobID := newGetReportingIDs(t)
	outDir := t.TempDir()
	app, stderr := newSourceDriftReportingApp(t)
	runtime, err := app.newCommandRuntime(commandGet, observationOptions{})
	if err != nil {
		t.Fatal(err)
	}
	closeErr := errors.New("authority close failed")
	completion := engine.TaskCompletion[engine.ReceiveResult]{
		Outcome:      engine.OutcomeFailed,
		FailureClass: engine.FailureLocal,
		Err:          closeErr,
		CleanupError: closeErr,
		Value: engine.ReceiveResult{
			Operation:   operation,
			Job:         jobID,
			Destination: outDir,
			Transfer: transfer.JobResult{
				Outcome: transfer.DirectTreeOutcomePaused,
				Progress: transfer.ReceiveProgressSnapshot{
					Discovery:            transfer.DiscoveryComplete,
					CountersExact:        true,
					RestartReusableBytes: 512,
				},
			},
			Recovery: engine.ReceiveRecoveryOutcome{
				Retention: engine.ReceiveRetentionCheckpoints,
				Reason:    engine.ReceiveRecoveryTransferFailure,
			}.WithInspectionRequired(),
		},
	}
	code := app.reportEngineReceive(completion, receiveReportContext{
		outputDirectory: outDir,
	}, runtime, nil)
	runtime.Close()
	if code != ExitFailure {
		t.Fatalf("exit=%d want=%d stderr=%q", code, ExitFailure, stderr.String())
	}
	assertContainsAndExcludes(t, stderr.String(), []string{
		"Saved partials: 512 B.",
		"Inspect the reported failure before retrying or removing saved progress.",
		fmt.Sprintf("Look for operation ID %x in: wind resume list -o", operation.Bytes()),
		"wind resume discard -o",
	}, []string{
		"wind resume retry",
	})
}

func TestNeedsInspectionWithoutOwnedOperationKeepsRetryOnlyLeadIn(t *testing.T) {
	_, jobID := newGetReportingIDs(t)
	outDir := t.TempDir()
	app, stderr := newSourceDriftReportingApp(t)
	runtime, err := app.newCommandRuntime(commandGet, observationOptions{})
	if err != nil {
		t.Fatal(err)
	}
	closeErr := errors.New("authority close failed")
	completion := engine.TaskCompletion[engine.ReceiveResult]{
		Outcome:      engine.OutcomeFailed,
		FailureClass: engine.FailureLocal,
		Err:          closeErr,
		CleanupError: closeErr,
		Value: engine.ReceiveResult{
			Job:         jobID,
			Destination: outDir,
			Recovery: engine.ReceiveRecoveryOutcome{
				Retention: engine.ReceiveRetentionCheckpoints,
				Reason:    engine.ReceiveRecoveryTransferFailure,
			}.WithInspectionRequired(),
		},
	}
	code := app.reportEngineReceive(completion, receiveReportContext{
		outputDirectory: outDir,
	}, runtime, nil)
	runtime.Close()
	if code != ExitFailure {
		t.Fatalf("exit=%d want=%d stderr=%q", code, ExitFailure, stderr.String())
	}
	assertContainsAndExcludes(t, stderr.String(), []string{
		"Inspect the reported failure before retrying.",
	}, []string{
		"removing saved progress",
		"wind resume",
	})
}

func TestContractFailureWithRetainedCheckpointsAvoidsRetryAdvice(t *testing.T) {
	operation, jobID := newGetReportingIDs(t)
	outDir := t.TempDir()
	app, stderr := newSourceDriftReportingApp(t)
	runtime, err := app.newCommandRuntime(commandGet, observationOptions{})
	if err != nil {
		t.Fatal(err)
	}
	completion := engine.TaskCompletion[engine.ReceiveResult]{
		Outcome:      engine.OutcomeFailed,
		FailureClass: engine.FailureLocal,
		Err:          engine.ErrInvalidReceiveResult,
		Value: engine.ReceiveResult{
			Operation:   operation,
			Job:         jobID,
			Destination: outDir,
			Transfer: transfer.JobResult{
				Outcome: transfer.DirectTreeOutcomePaused,
				Progress: transfer.ReceiveProgressSnapshot{
					Discovery:            transfer.DiscoveryComplete,
					CountersExact:        true,
					RestartReusableBytes: 512,
				},
			},
			Recovery: engine.ReceiveRecoveryOutcome{
				Retention: engine.ReceiveRetentionCheckpoints,
				Reason:    engine.ReceiveRecoveryContractFailure,
			},
		},
	}
	code := app.reportEngineReceive(completion, receiveReportContext{
		outputDirectory: outDir,
	}, runtime, nil)
	runtime.Close()
	if code != ExitFailure {
		t.Fatalf("exit=%d want=%d stderr=%q", code, ExitFailure, stderr.String())
	}
	assertContainsAndExcludes(t, stderr.String(), []string{
		"Inspect the reported failure.",
		fmt.Sprintf("Look for operation ID %x in: wind resume list -o", operation.Bytes()),
		"wind resume discard -o",
	}, []string{
		"Saved partials",
		"before retrying",
		"wind resume retry",
	})
}

func TestFinalizeRetirementFailureReportsFailedInsteadOfPausedOrStopped(t *testing.T) {
	outputIO, err := transferfault.NewOutput(transferfault.ScopeOutputPause, transferfault.OutputStateIO)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name       string
		retirement output.OperationRetirement
		connErr    error
		wantHas    []string
		wantNot    []string
	}{
		{
			name:       "retired trailing close error",
			retirement: output.OperationRetired,
			wantHas: []string{
				"Inspect the reported failure.",
				"Download failed after",
			},
			wantNot: []string{
				"Download paused",
				"Download stopped",
				"The share has stopped",
				"wind resume",
			},
		},
		{
			name:       "retired trailing close error with teardown share stop",
			retirement: output.OperationRetired,
			connErr:    relayset.ErrReceiverShareStopped,
			wantHas: []string{
				"Inspect the reported failure.",
				"Download failed after",
			},
			wantNot: []string{
				"Download paused",
				"Download stopped",
				"The share has stopped",
				"wind resume",
			},
		},
		{
			name:       "cleanup pending scratch removal failure",
			retirement: output.OperationCleanupPending,
			wantHas: []string{
				"Unfinished output cleanup did not finish. Inspect the reported failure before removing saved progress.",
				"wind resume list -o",
				"wind resume discard -o",
				"Download failed after",
			},
			wantNot: []string{
				"Download paused",
				"Download stopped",
				"The share has stopped",
				"wind resume retry",
			},
		},
		{
			name:       "cleanup pending with teardown share stop suppresses share stop",
			retirement: output.OperationCleanupPending,
			connErr:    relayset.ErrReceiverShareStopped,
			wantHas: []string{
				"Unfinished output cleanup did not finish. Inspect the reported failure before removing saved progress.",
				"wind resume list -o",
				"wind resume discard -o",
				"Download failed after",
			},
			wantNot: []string{
				"Download paused",
				"Download stopped",
				"The share has stopped",
				"wind resume retry",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			operation, jobID := newGetReportingIDs(t)
			outDir := t.TempDir()
			app, stderr := newSourceDriftReportingApp(t)
			runtime, err := app.newCommandRuntime(commandGet, observationOptions{})
			if err != nil {
				t.Fatal(err)
			}
			settled, err := engine.SettleReceive(engine.ReceiveSettlementInput{
				Result: transfer.JobResult{
					Outcome:           transfer.DirectTreeOutcomePaused,
					SettlementFailure: transferfault.Wrap(outputIO, errors.New("retire close failed")),
					SettlementFault:   outputIO,
					SucceededFiles:    1,
					Progress: transfer.ReceiveProgressSnapshot{
						Discovery:       transfer.DiscoveryComplete,
						CountersExact:   true,
						DiscoveredFiles: 1,
						DiscoveredBytes: 128,
						PublishedFiles:  1,
						PublishedBytes:  128,
						VerifiedBytes:   128,
						FileOutcomes:    transfer.FileOutcomeSummary{DownloadedFiles: 1},
					},
				},
				ConnectionError: tc.connErr,
				Destination:     outDir,
				Operation:       operation,
				Job:             jobID,
				Retirement:      tc.retirement,
			})
			if err != nil {
				t.Fatal(err)
			}
			code := app.reportEngineReceive(settled, receiveReportContext{
				outputDirectory: outDir,
			}, runtime, nil)
			runtime.Close()
			if code != ExitFailure {
				t.Fatalf("exit=%d want=%d stderr=%q", code, ExitFailure, stderr.String())
			}
			assertContainsAndExcludes(t, stderr.String(), tc.wantHas, tc.wantNot)
		})
	}
}
