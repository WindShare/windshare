package cli

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/windshare/windshare/cmd/wind/internal/terminalcanvas"
	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/core/transfer"
	transferfault "github.com/windshare/windshare/core/transfer/fault"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/engine"
)

func newSourceDriftReportingApp(t *testing.T) (*App, *bytes.Buffer) {
	t.Helper()
	stderr := &bytes.Buffer{}
	return &App{Stderr: stderr, terminalCapabilities: terminalcanvas.CapabilityProviderFunc(func() terminalcanvas.Capabilities {
		return terminalcanvas.Capabilities{Columns: 500}
	})}, stderr
}

func sourceDriftJob(t *testing.T) transfer.JobResult {
	t.Helper()
	drift, err := transferfault.NewSource(transferfault.ScopeFileLocal, transferfault.SourceRevisionChanged)
	if err != nil {
		t.Fatal(err)
	}
	return transfer.JobResult{
		Outcome: transfer.DirectTreeOutcomePartial, SourceDriftFault: drift,
		Files: []transfer.FileJobFailure{{Path: "e/b.txt", Stage: transfer.FailureRevisionOpen, Fault: drift}},
		Progress: transfer.ReceiveProgressSnapshot{
			Discovery: transfer.DiscoveryComplete, CountersExact: true, DiscoveredFiles: 2, PublishedFiles: 1,
			RestartReusableBytes: 4096, FileOutcomes: transfer.FileOutcomeSummary{DownloadedFiles: 1, FailedFiles: 1},
		},
	}
}

func reportSourceDrift(t *testing.T, job transfer.JobResult, contextErr error, retention engine.ReceiveProgressRetention) (int, string, receivecontract.OperationID) {
	t.Helper()
	return reportSourceDriftAt(t, job, contextErr, retention, "")
}

// reportSourceDriftAt reports as a command whose absolute -o directory is
// outputDirectory; empty means the report has no directory to name.
func reportSourceDriftAt(t *testing.T, job transfer.JobResult, contextErr error, retention engine.ReceiveProgressRetention, outputDirectory string) (int, string, receivecontract.OperationID) {
	t.Helper()
	operation, jobID := newGetReportingIDs(t)
	app, stderr := newSourceDriftReportingApp(t)
	runtime, err := app.newCommandRuntime(commandGet, observationOptions{})
	if err != nil {
		t.Fatal(err)
	}
	settled, err := engine.SettleReceive(engine.ReceiveSettlementInput{
		Result: job, ContextError: contextErr, Destination: t.TempDir(), Operation: operation, Job: jobID,
	})
	if err != nil {
		t.Fatal(err)
	}
	settled.Value.Recovery.Retention = retention
	code := app.reportEngineReceive(settled, receiveReportContext{outputDirectory: outputDirectory}, runtime, nil)
	runtime.Close()
	return code, stderr.String(), operation
}

func assertContainsAndExcludes(t *testing.T, output string, present, absent []string) {
	t.Helper()
	for _, want := range present {
		if !strings.Contains(output, want) {
			t.Fatalf("stderr=%q missing %q", output, want)
		}
	}
	for _, unwanted := range absent {
		if strings.Contains(output, unwanted) {
			t.Fatalf("stderr=%q unexpectedly contains %q", output, unwanted)
		}
	}
}

func TestSourceDriftReportingMatchesSameLinkViability(t *testing.T) {
	t.Run("pure drift with checkpoints stops and guides to new link", func(t *testing.T) {
		code, output, operation := reportSourceDrift(t, sourceDriftJob(t), nil, engine.ReceiveRetentionCheckpoints)
		if code != ExitDrift {
			t.Fatalf("exit=%d stderr=%q", code, output)
		}
		assertContainsAndExcludes(t, output, []string{
			`"e/b.txt"`,
			changedSourceLabel,
			"new link",
			fmt.Sprintf("%x", operation.Bytes()),
			"wind resume list",
			"Download stopped",
			"because the source changed",
			"1 downloaded",
			"1 failed",
		}, []string{"wind resume retry", "Saved partials", "finished partially"})
	})

	t.Run("paused mid-transfer drift stops and guides to new link without retry", func(t *testing.T) {
		job := sourceDriftJob(t)
		job.Files[0].Stage = transfer.FailureBlockTransfer
		job.Progress.FileOutcomes.FailedFiles = 0
		job.Progress.FileOutcomes.PausedFiles = 1
		code, output, _ := reportSourceDrift(t, job, nil, engine.ReceiveRetentionDiscarded)
		if code != ExitDrift {
			t.Fatalf("exit=%d stderr=%q", code, output)
		}
		assertContainsAndExcludes(t, output, []string{
			`"e/b.txt"`,
			changedSourceLabel,
			"new link",
			"Download stopped",
			"because the source changed",
			"1 downloaded",
			"1 unfinished",
		}, []string{"wind resume", "Saved partials", "finished partially", "1 paused"})
	})

	t.Run("pure drift after discard omits resume commands and keeps new link guidance", func(t *testing.T) {
		code, output, _ := reportSourceDrift(t, sourceDriftJob(t), nil, engine.ReceiveRetentionDiscarded)
		if code != ExitDrift {
			t.Fatalf("exit=%d stderr=%q", code, output)
		}
		assertContainsAndExcludes(t, output, []string{
			"new link",
			"Download stopped",
			"because the source changed",
			"1 downloaded",
			"1 failed",
		}, []string{"wind resume", "finished partially"})
	})

	t.Run("replaced directory stops and guides to new link instead of same-link retry", func(t *testing.T) {
		stale, err := transferfault.NewCatalog(transferfault.ScopeDirectoryLocal, transferfault.CatalogDirectoryStale)
		if err != nil {
			t.Fatal(err)
		}
		job := sourceDriftJob(t)
		job.SourceDriftFault = stale
		job.Files = nil
		job.Directories = []transfer.DirectoryJobFailure{{Path: "e/d", Stage: transfer.FailureDirectoryDiscovery, Fault: stale}}
		job.Progress.Discovery = transfer.DiscoveryFailed
		job.Progress.DiscoveredFiles = 1
		job.Progress.FileOutcomes.FailedFiles = 0
		code, output, _ := reportSourceDrift(t, job, nil, engine.ReceiveRetentionDiscarded)
		if code != ExitDrift {
			t.Fatalf("exit=%d stderr=%q", code, output)
		}
		assertContainsAndExcludes(t, output, []string{
			`"e/d"`,
			changedSourceLabel,
			"new link",
			"Download stopped",
			"because the source changed",
			"1 directory failed",
		}, []string{"wind resume", "Saved partials", "finished partially"})
	})

	t.Run("pure drift with failed auto-retire keeps new-link guidance and cleanup commands", func(t *testing.T) {
		operation, jobID := newGetReportingIDs(t)
		app, stderr := newSourceDriftReportingApp(t)
		runtime, err := app.newCommandRuntime(commandGet, observationOptions{})
		if err != nil {
			t.Fatal(err)
		}
		job := sourceDriftJob(t)
		completion := engine.TaskCompletion[engine.ReceiveResult]{
			Settlement: engine.TaskSettlement{
				Outcome:      engine.OutcomeFailed,
				FailureClass: engine.FailureSourceDrift,
				Err:          engine.ReceiveFailure{Fault: job.SourceDriftFault},
				CleanupError: errors.New("remove scratch failed"),
				CleanupClass: engine.FailureLocal,
			},
			Value: engine.ReceiveResult{
				Operation:   operation,
				Job:         jobID,
				Destination: t.TempDir(),
				Transfer:    job,
				Recovery: engine.ReceiveRecoveryOutcome{
					Retention:   engine.ReceiveRetentionCleanupPending,
					Reason:      engine.ReceiveRecoveryTransferFailure,
					SourceDrift: engine.ReceiveSourceDriftExhausted,
				},
			},
		}
		code := app.reportEngineReceive(completion, receiveReportContext{}, runtime, nil)
		runtime.Close()
		if code != ExitFailure {
			t.Fatalf("exit=%d want=%d stderr=%q", code, ExitFailure, stderr.String())
		}
		assertContainsAndExcludes(t, stderr.String(), []string{
			changedSourceGuidance,
			"Inspect the reported failure before removing saved progress.",
			"Cleanup also failed: An unexpected error occurred.",
			fmt.Sprintf("%x", operation.Bytes()),
			"wind resume list",
			"wind resume discard",
			"Download stopped",
			"because the source changed",
			"changed during transfer",
		}, []string{"Saved partials", "before retrying", "wind resume retry"})
	})

	t.Run("cleanup pending without source drift avoids retry advice", func(t *testing.T) {
		operation, jobID := newGetReportingIDs(t)
		app, stderr := newSourceDriftReportingApp(t)
		runtime, err := app.newCommandRuntime(commandGet, observationOptions{})
		if err != nil {
			t.Fatal(err)
		}
		completion := engine.TaskCompletion[engine.ReceiveResult]{
			Settlement: engine.TaskSettlement{
				Outcome:      engine.OutcomeFailed,
				FailureClass: engine.FailureLocal,
				CleanupError: errors.New("retire control dir failed"),
				CleanupClass: engine.FailureLocal,
			},
			Value: engine.ReceiveResult{
				Operation:   operation,
				Job:         jobID,
				Destination: t.TempDir(),
				Transfer: transfer.JobResult{
					Outcome: transfer.DirectTreeOutcomePaused,
					Progress: transfer.ReceiveProgressSnapshot{
						RestartReusableBytes: 4096,
					},
				},
				Recovery: engine.ReceiveRecoveryOutcome{
					Retention: engine.ReceiveRetentionCleanupPending,
					Reason:    engine.ReceiveRecoveryTransferFailure,
				},
			},
		}
		code := app.reportEngineReceive(completion, receiveReportContext{}, runtime, nil)
		runtime.Close()
		if code != ExitFailure {
			t.Fatalf("exit=%d want=%d stderr=%q", code, ExitFailure, stderr.String())
		}
		assertContainsAndExcludes(t, stderr.String(), []string{
			"Unfinished output cleanup did not finish. Inspect the reported failure before removing saved progress.",
			fmt.Sprintf("%x", operation.Bytes()),
			"wind resume list",
			"wind resume discard",
		}, []string{"Saved partials", "before retrying", "wind resume retry", "Cleanup also failed:"})
	})

	t.Run("mixed drift with unfinished sibling keeps same-link retry", func(t *testing.T) {
		job := sourceDriftJob(t)
		job.Outcome = transfer.DirectTreeOutcomePaused
		job.TerminationCause, job.TerminationInterruption = context.Canceled, transfer.TransferInterruptionCanceled
		job.Progress.DiscoveredFiles++
		job.Progress.FileOutcomes.PausedFiles++
		code, output, operation := reportSourceDrift(t, job, context.Canceled, engine.ReceiveRetentionCheckpoints)
		if code != ExitDrift {
			t.Fatalf("exit=%d stderr=%q", code, output)
		}
		assertContainsAndExcludes(t, output, []string{
			`"e/b.txt"`,
			changedSourceLabel,
			"Saved partials",
			"new link",
			fmt.Sprintf("wind resume retry -o <original-directory> --operation %x", operation.Bytes()),
			"Download paused",
		}, []string{"Download stopped"})
	})
}

func TestSourceDriftPromptMatchesOfferedActions(t *testing.T) {
	t.Run("mixed drift keeps retry and notes changed items", func(t *testing.T) {
		app, stderr := newSourceDriftReportingApp(t)
		pause := engine.ReceivePause{
			Recovery: engine.ReceiveRecoveryOutcome{
				Retention: engine.ReceiveRetentionCheckpoints, Reason: engine.ReceiveRecoveryTransferFailure, SourceDrift: engine.ReceiveSourceDriftPartial,
			},
			Failure: engine.Failure{Code: engine.FailureSourceChanged},
			Actions: []engine.ReceiveRecoveryAction{engine.ReceiveRecoveryRetry, engine.ReceiveRecoveryDiscard, engine.ReceiveRecoveryExit},
			ItemFailures: engine.ReceiveItemFailures{
				Files: []engine.ReceiveFileFailure{{Path: "e/b.txt", Kind: engine.ReceiveFileFailureSourceChanged}},
			},
			Transfer: sourceDriftJob(t),
		}
		action, err := app.promptReceiveRecovery(t.Context(), bufio.NewReader(strings.NewReader("r\n")), pause)
		output := stderr.String()
		if err != nil || action != engine.ReceiveRecoveryRetry {
			t.Fatalf("action=%d err=%v stderr=%q", action, err, output)
		}
		assertContainsAndExcludes(t, output, []string{
			"Download paused",
			"new link",
			"[r/d/e]",
		}, []string{"Download stopped"})
	})
}

func TestShareStopWithoutRetainedOutputOmitsCleanupGuidance(t *testing.T) {
	directory := "/home/me/My Downloads"
	if hostShellIsWindows() {
		directory = `C:\Users\me\My Downloads`
	}

	for _, tc := range []struct {
		name      string
		retention engine.ReceiveProgressRetention
		shareStop engine.ReceiveShareStopSource
	}{
		{"fresh stop without retained output", engine.ReceiveRetentionNone, engine.ReceiveShareStopSender},
		{"auto-retired stop discards scratch", engine.ReceiveRetentionDiscarded, engine.ReceiveShareStopRelays},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app, stderr := newSourceDriftReportingApp(t)
			runtime, err := app.newCommandRuntime(commandGet, observationOptions{})
			if err != nil {
				t.Fatal(err)
			}
			completion := engine.TaskCompletion[engine.ReceiveResult]{
				Outcome:      engine.OutcomeFailed,
				FailureClass: engine.FailureNetwork,
				Err:          relayset.ErrReceiverShareStopped,
				Value: engine.ReceiveResult{
					Destination: directory,
					Recovery: engine.ReceiveRecoveryOutcome{
						Retention: tc.retention,
						Reason:    engine.ReceiveRecoveryTransferFailure,
						ShareStop: tc.shareStop,
					},
				},
			}
			code := app.reportEngineReceive(completion, receiveReportContext{outputDirectory: directory}, runtime, nil)
			runtime.Close()
			if code != ExitNetwork {
				t.Fatalf("exit=%d stderr=%q", code, stderr.String())
			}
			assertContainsAndExcludes(t, stderr.String(), []string{
				"This share has stopped.",
			}, []string{"wind resume list", "wind resume discard"})
		})
	}
}
