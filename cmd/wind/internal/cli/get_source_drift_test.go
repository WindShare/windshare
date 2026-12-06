package cli

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/windshare/windshare/cmd/wind/internal/terminalcanvas"
	"github.com/windshare/windshare/core/transfer"
	transferfault "github.com/windshare/windshare/core/transfer/fault"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/output"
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
		code, output, operation := reportSourceDrift(t, job, nil, engine.ReceiveRetentionCheckpoints)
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
			"1 unfinished",
		}, []string{"wind resume retry", "Saved partials", "finished partially", "1 paused"})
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
		code, output, operation := reportSourceDrift(t, job, nil, engine.ReceiveRetentionCheckpoints)
		if code != ExitDrift {
			t.Fatalf("exit=%d stderr=%q", code, output)
		}
		assertContainsAndExcludes(t, output, []string{
			`"e/d"`,
			changedSourceLabel,
			"new link",
			fmt.Sprintf("%x", operation.Bytes()),
			"wind resume list",
			"Download stopped",
			"because the source changed",
			"1 directory failed",
		}, []string{"wind resume retry", "Saved partials", "finished partially"})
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
	t.Run("pure drift rejects retry and offers discard or exit", func(t *testing.T) {
		app, stderr := newSourceDriftReportingApp(t)
		pause := engine.ReceivePause{
			Recovery: engine.ReceiveRecoveryOutcome{
				Retention: engine.ReceiveRetentionCheckpoints, Reason: engine.ReceiveRecoverySourceChanged, HasSourceDrift: true,
			},
			Actions: []engine.ReceiveRecoveryAction{engine.ReceiveRecoveryDiscard, engine.ReceiveRecoveryExit},
			ItemFailures: engine.ReceiveItemFailures{
				Files: []engine.ReceiveFileFailure{{Path: "e/b.txt", Kind: engine.ReceiveFileFailureSourceChanged}},
			},
			Transfer: sourceDriftJob(t),
		}
		action, err := app.promptReceiveRecovery(t.Context(), bufio.NewReader(strings.NewReader("r\nd\n")), pause)
		output := stderr.String()
		if err != nil || action != engine.ReceiveRecoveryDiscard {
			t.Fatalf("action=%d err=%v stderr=%q", action, err, output)
		}
		assertContainsAndExcludes(t, output, []string{
			"Download stopped",
			`"e/b.txt"`,
			changedSourceLabel,
			"[d/e]",
		}, []string{"retry", "[r/d/e]"})
	})

	t.Run("mixed drift keeps retry and notes changed items", func(t *testing.T) {
		app, stderr := newSourceDriftReportingApp(t)
		pause := engine.ReceivePause{
			Recovery: engine.ReceiveRecoveryOutcome{
				Retention: engine.ReceiveRetentionCheckpoints, Reason: engine.ReceiveRecoveryTransferFailure, HasSourceDrift: true,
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

	t.Run("stopped share with drift withholds retry", func(t *testing.T) {
		app, stderr := newSourceDriftReportingApp(t)
		job := sourceDriftJob(t)
		job.Progress.DiscoveredFiles++
		pause := engine.ReceivePause{
			Recovery: engine.ReceiveRecoveryOutcome{
				Retention: engine.ReceiveRetentionCheckpoints, Reason: engine.ReceiveRecoveryTransferFailure,
				ShareStop: engine.ReceiveShareStopSender, HasSourceDrift: true,
			},
			Actions: []engine.ReceiveRecoveryAction{engine.ReceiveRecoveryDiscard, engine.ReceiveRecoveryExit},
			ItemFailures: engine.ReceiveItemFailures{
				Files: []engine.ReceiveFileFailure{{Path: "e/b.txt", Kind: engine.ReceiveFileFailureSourceChanged}},
			},
			Transfer: job,
		}
		action, err := app.promptReceiveRecovery(t.Context(), bufio.NewReader(strings.NewReader("e\n")), pause)
		output := stderr.String()
		if err != nil || action != engine.ReceiveRecoveryExit {
			t.Fatalf("action=%d err=%v stderr=%q", action, err, output)
		}
		assertContainsAndExcludes(t, output, []string{
			"Download stopped",
			`"e/b.txt"`,
			"[d/e]",
		}, []string{"Retry", "retry"})
	})
}

func TestRecordedRetainedRejectionReportsCleanupGuidance(t *testing.T) {
	directory := "/home/me/My Downloads"
	wantArg := `'/home/me/My Downloads'`
	if hostShellIsWindows() {
		directory = `C:\Users\me\My Downloads`
		wantArg = `"C:\Users\me\My Downloads"`
	}

	t.Run("persisted source-changed preparation rejection guides to new link and cleanup", func(t *testing.T) {
		app, stderr := newSourceDriftReportingApp(t)
		runtime, err := app.newCommandRuntime(commandGet, observationOptions{})
		if err != nil {
			t.Fatal(err)
		}
		completion := engine.TaskCompletion[engine.ReceiveResult]{
			Outcome:      engine.OutcomeFailed,
			FailureClass: engine.FailureSourceDrift,
			Err:          output.ErrSourceChanged,
			Value: engine.ReceiveResult{
				Destination: directory,
				Recovery: engine.ReceiveRecoveryOutcome{
					Retention:      engine.ReceiveRetentionNone,
					Reason:         engine.ReceiveRecoverySourceChanged,
					HasSourceDrift: true,
				},
			},
		}
		code := app.reportEngineReceive(completion, receiveReportContext{outputDirectory: directory}, runtime, nil)
		runtime.Close()
		if code != ExitDrift {
			t.Fatalf("exit=%d stderr=%q", code, stderr.String())
		}
		assertContainsAndExcludes(t, stderr.String(), []string{
			changedSourceGuidance,
			fmt.Sprintf("Inspect saved unfinished output in: wind resume list -o %s\n", wantArg),
			fmt.Sprintf("run wind resume discard -o %s --item <N> in an interactive terminal.", wantArg),
		}, []string{"wind resume retry", "Look for operation ID", wantArg + "."})
	})

	t.Run("persisted share-stopped preparation rejection guides to cleanup", func(t *testing.T) {
		app, stderr := newSourceDriftReportingApp(t)
		runtime, err := app.newCommandRuntime(commandGet, observationOptions{})
		if err != nil {
			t.Fatal(err)
		}
		completion := engine.TaskCompletion[engine.ReceiveResult]{
			Outcome:      engine.OutcomeFailed,
			FailureClass: engine.FailureNetwork,
			Err:          output.ErrShareStopped,
			Value: engine.ReceiveResult{
				Destination: directory,
				Recovery: engine.ReceiveRecoveryOutcome{
					Retention: engine.ReceiveRetentionNone,
					Reason:    engine.ReceiveRecoveryTransferFailure,
					ShareStop: engine.ReceiveShareStopRecorded,
				},
			},
		}
		code := app.reportEngineReceive(completion, receiveReportContext{outputDirectory: directory}, runtime, nil)
		runtime.Close()
		if code != ExitNetwork {
			t.Fatalf("exit=%d stderr=%q", code, stderr.String())
		}
		assertContainsAndExcludes(t, stderr.String(), []string{
			fmt.Sprintf("Inspect saved unfinished output in: wind resume list -o %s\n", wantArg),
			fmt.Sprintf("run wind resume discard -o %s --item <N> in an interactive terminal.", wantArg),
			"This share has stopped.",
		}, []string{"wind resume retry", "Look for operation ID"})
	})

	t.Run("fresh share stop without retained output omits cleanup guidance", func(t *testing.T) {
		app, stderr := newSourceDriftReportingApp(t)
		runtime, err := app.newCommandRuntime(commandGet, observationOptions{})
		if err != nil {
			t.Fatal(err)
		}
		completion := engine.TaskCompletion[engine.ReceiveResult]{
			Outcome:      engine.OutcomeFailed,
			FailureClass: engine.FailureNetwork,
			Err:          output.ErrShareStopped,
			Value: engine.ReceiveResult{
				Destination: directory,
				Recovery: engine.ReceiveRecoveryOutcome{
					Retention: engine.ReceiveRetentionNone,
					Reason:    engine.ReceiveRecoveryTransferFailure,
					ShareStop: engine.ReceiveShareStopSender,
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
