package cli

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/windshare/windshare/cmd/wind/internal/terminalcanvas"
	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/downloadmetrics"
	"github.com/windshare/windshare/core/liveshare"
	"github.com/windshare/windshare/core/transfer"
	transferfault "github.com/windshare/windshare/core/transfer/fault"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/output"
	"github.com/windshare/windshare/engine/relayprofile"
	"github.com/windshare/windshare/internal/diaglog"
)

func TestShareEngineCloseFailureAlignsExitCodeTraceAndSummary(t *testing.T) {
	t.Run("published", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		relays := &cliShareRelays{
			accepting:      make(chan struct{}),
			stopped:        make(chan struct{}),
			cleanupStarted: make(chan context.Context, 1),
			cleanupRelease: make(chan struct{}),
		}
		close(relays.cleanupRelease)

		var stdout, stderr bytes.Buffer
		trace := newFakeUserTrace(diaglog.RunStatus{})
		app := &App{
			Stdout: &cancelOnWriteBuffer{buf: &stdout, cancel: cancel},
			Stderr: &stderr,
			Stdin:  strings.NewReader(""),
			terminalCapabilities: terminalcanvas.CapabilityProviderFunc(func() terminalcanvas.Capabilities {
				return terminalcanvas.Capabilities{Columns: 200}
			}),
			engineConfig: engine.Config{Share: engine.ShareDependencies{
				Prepare: func(ctx context.Context, config liveshare.SenderConfig) (engine.PreparedShare, error) {
					leakCatalogBudget(t, config.CatalogBudget)
					prepared, err := liveshare.PrepareSender(ctx, config)
					if prepared == nil {
						return nil, err
					}
					return preparedSenderAdapter{PreparedSender: prepared}, err
				},
				Relays:      func(context.Context, []relayprofile.Registration) (engine.ShareRelays, error) { return relays, nil },
				PollNetwork: func(ctx context.Context, _ func()) { <-ctx.Done() },
			}},
			openUserTrace: func(diaglog.Target, string, diaglog.RunOptions) (runTraceRecorder, error) {
				return trace, nil
			},
		}
		t.Cleanup(app.closeTerminalOutput)

		code := app.Run(ctx, []string{
			"share", t.TempDir(),
			"--relay", relays.ReadyRelayURL(),
			"--front-url", "https://front.example",
			"--trace", filepath.Join(t.TempDir(), "share.ndjson"),
		})
		if code != ExitFailure {
			t.Fatalf("exit=%d want=%d stderr=%q", code, ExitFailure, stderr.String())
		}
		if stdout.Len() == 0 {
			t.Fatal("published share did not write capability link")
		}
		output := stderr.String()
		if strings.Contains(output, "Sharing stopped") {
			t.Fatalf("stderr reported clean stop after Engine.Close failure: %q", output)
		}
		closeIdx := strings.Index(output, "wind: close application:")
		failIdx := strings.Index(output, "Sharing failed:")
		if closeIdx < 0 || failIdx < 0 || closeIdx >= failIdx {
			t.Fatalf("stderr order = %q", output)
		}

		records := trace.recorded()
		shutdownIdx, terminalIdx := -1, -1
		var stopped struct {
			Publication    string `json:"publication"`
			ExitCode       int    `json:"exit_code"`
			StoppedCleanly bool   `json:"stopped_cleanly"`
			Failure        *struct {
				Code string `json:"code"`
			} `json:"failure"`
		}
		for i, rec := range records {
			switch rec.Event {
			case "engine_shutdown_failed":
				shutdownIdx = i
			case "sharing_stopped":
				terminalIdx = i
				decodeRecordPayload(t, rec.Payload, &stopped)
			}
		}
		if shutdownIdx < 0 || terminalIdx < 0 || shutdownIdx >= terminalIdx {
			t.Fatalf("trace order shutdown=%d terminal=%d records=%#v", shutdownIdx, terminalIdx, records)
		}
		if stopped.Publication != "published" || stopped.ExitCode != ExitFailure ||
			stopped.StoppedCleanly || stopped.Failure == nil || stopped.Failure.Code != "unexpected" {
			t.Fatalf("sharing_stopped = %+v", stopped)
		}
	})

	t.Run("unpublished", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		waitReadyEntered := make(chan struct{})
		relays := &blockingReadyRelays{
			stopped:          make(chan struct{}),
			cleanupStarted:   make(chan context.Context, 1),
			cleanupRelease:   make(chan struct{}),
			waitReadyEntered: waitReadyEntered,
		}
		close(relays.cleanupRelease)
		go func() {
			<-waitReadyEntered
			cancel()
		}()

		var stdout, stderr bytes.Buffer
		trace := newFakeUserTrace(diaglog.RunStatus{})
		app := &App{
			Stdout: &stdout,
			Stderr: &stderr,
			Stdin:  strings.NewReader(""),
			terminalCapabilities: terminalcanvas.CapabilityProviderFunc(func() terminalcanvas.Capabilities {
				return terminalcanvas.Capabilities{Columns: 200}
			}),
			engineConfig: engine.Config{Share: engine.ShareDependencies{
				Prepare: func(ctx context.Context, config liveshare.SenderConfig) (engine.PreparedShare, error) {
					leakCatalogBudget(t, config.CatalogBudget)
					prepared, err := liveshare.PrepareSender(ctx, config)
					if prepared == nil {
						return nil, err
					}
					return preparedSenderAdapter{PreparedSender: prepared}, err
				},
				Relays:      func(context.Context, []relayprofile.Registration) (engine.ShareRelays, error) { return relays, nil },
				PollNetwork: func(ctx context.Context, _ func()) { <-ctx.Done() },
			}},
			openUserTrace: func(diaglog.Target, string, diaglog.RunOptions) (runTraceRecorder, error) {
				return trace, nil
			},
		}
		t.Cleanup(app.closeTerminalOutput)

		code := app.Run(ctx, []string{
			"share", t.TempDir(),
			"--relay", relays.ReadyRelayURL(),
			"--front-url", "https://front.example",
			"--trace", filepath.Join(t.TempDir(), "share.ndjson"),
		})
		if code != ExitFailure || stdout.Len() != 0 {
			t.Fatalf("exit=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
		}
		output := stderr.String()
		if strings.Contains(output, "Sharing canceled") {
			t.Fatalf("stderr reported clean cancel after Engine.Close failure: %q", output)
		}
		closeIdx := strings.Index(output, "wind: close application:")
		errIdx := strings.Index(output, "Error:")
		if closeIdx < 0 || errIdx < 0 || closeIdx >= errIdx {
			t.Fatalf("stderr order = %q", output)
		}

		records := trace.recorded()
		shutdownIdx, failedIdx := -1, -1
		var failed struct {
			ExitCode int `json:"exit_code"`
			Failure  struct {
				Code string `json:"code"`
			} `json:"failure"`
		}
		for i, rec := range records {
			switch rec.Event {
			case "engine_shutdown_failed":
				shutdownIdx = i
			case "command_failed":
				failedIdx = i
				decodeRecordPayload(t, rec.Payload, &failed)
			case "sharing_stopped":
				t.Fatalf("unpublished engine close failure emitted sharing_stopped: %+v", rec)
			}
		}
		if shutdownIdx < 0 || failedIdx < 0 || shutdownIdx >= failedIdx {
			t.Fatalf("trace order shutdown=%d failed=%d records=%#v", shutdownIdx, failedIdx, records)
		}
		if failed.ExitCode != ExitFailure || failed.Failure.Code != "unexpected" {
			t.Fatalf("command_failed = %+v", failed)
		}
	})
}

func TestGetEngineCloseFailurePreservesPublishedSummaryWithoutGreenCompletion(t *testing.T) {
	stderr := &bytes.Buffer{}
	recorder := newFakeUserTrace(diaglog.RunStatus{})
	app := &App{
		Stderr: stderr,
		terminalCapabilities: terminalcanvas.CapabilityProviderFunc(func() terminalcanvas.Capabilities {
			return terminalcanvas.Capabilities{Columns: 500}
		}),
		openUserTrace: func(diaglog.Target, string, diaglog.RunOptions) (runTraceRecorder, error) {
			return recorder, nil
		},
	}
	t.Cleanup(app.closeTerminalOutput)

	runtime, err := app.newCommandRuntime(commandGet, testExactTraceOptions(filepath.Join(t.TempDir(), "get.ndjson")))
	if err != nil {
		t.Fatal(err)
	}
	settlement, err := transfer.NewDirectTreeSettlement(transfer.DirectTreeSettlementSuccess)
	if err != nil {
		t.Fatal(err)
	}
	receiveID, jobID := newGetReportingIDs(t)
	destination := filepath.Join(t.TempDir(), "project")
	settled, err := engine.SettleReceive(engine.ReceiveSettlementInput{
		Result: transfer.JobResult{
			Outcome: transfer.DirectTreeOutcomeSuccess, Settlement: settlement, SucceededFiles: 1,
			Progress: transfer.ReceiveProgressSnapshot{
				Discovery: transfer.DiscoveryComplete, CountersExact: true,
				DiscoveredFiles: 1, DiscoveredBytes: 4, VerifiedBytes: 4,
				PublishedFiles: 1, PublishedBytes: 4,
				FileOutcomes: transfer.FileOutcomeSummary{DownloadedFiles: 1},
			},
		},
		Destination: destination,
		NameAdjustments: engine.NameAdjustmentSummary{
			Count: 1,
			Samples: []engine.NameAdjustment{
				{LogicalPath: "sub/CON.txt", PhysicalPath: "sub/entry-CON.windshare-01.txt"},
			},
		},
		Operation: receiveID,
		Job:       jobID,
		Elapsed:   time.Second,
		Connectivity: downloadmetrics.Snapshot{
			DownloadID:  "dl-1",
			DirectBytes: 4,
			Final:       true,
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	closeErr := &engine.UnreleasedResourcesError{CacheBytes: 4096}
	closeEngine := app.observeApplicationClose(func() error { return closeErr })
	code := app.reportReceiveTask(engine.TaskResult[engine.ReceiveResult]{Completion: settled}, receiveReportContext{}, runtime, closeEngine())
	_ = closeEngine()
	runtime.Close()

	if code != ExitFailure {
		t.Fatalf("exit=%d want=%d", code, ExitFailure)
	}
	output := stderr.String()
	if strings.Contains(output, "Download completed") {
		t.Fatalf("stderr reported green completion after Engine.Close failure: %q", output)
	}
	closeIdx := strings.Index(output, "wind: close application:")
	failIdx := strings.Index(output, "Download failed")
	if closeIdx < 0 || failIdx < 0 || closeIdx >= failIdx {
		t.Fatalf("stderr order = %q", output)
	}
	for _, want := range []string{
		"4096 cached bytes",
		"Destination: " + destination,
		"1 downloaded",
		"4 B",
		"1 item saved under a compatible name:",
		"sub/CON.txt -> sub/entry-CON.windshare-01.txt",
		"An unexpected error occurred.",
	} {
		if !strings.Contains(output, want) {
			t.Fatalf("stderr=%q missing %q", output, want)
		}
	}

	var settledPayload struct {
		ResultStatus         string            `json:"result_status"`
		ExitCode             int               `json:"exit_code"`
		PublishedBytes       string            `json:"published_bytes"`
		NameAdjustments      string            `json:"name_adjustments"`
		FileOutcomes         map[string]string `json:"file_outcomes"`
		DownloadConnectivity *struct {
			DownloadID  string `json:"download_id"`
			DirectBytes string `json:"direct_bytes"`
		} `json:"download_connectivity"`
		Failure *struct {
			Code string `json:"code"`
		} `json:"failure"`
	}
	foundSettled := false
	for _, rec := range recorder.recorded() {
		if rec.Event == "transfer_settled" {
			foundSettled = true
			if rec.Level != "error" {
				t.Fatalf("transfer_settled level = %q, want error", rec.Level)
			}
			decodeRecordPayload(t, rec.Payload, &settledPayload)
		}
	}
	if !foundSettled {
		t.Fatal("transfer_settled missing from trace")
	}
	if settledPayload.ResultStatus != "failed" || settledPayload.ExitCode != ExitFailure ||
		settledPayload.PublishedBytes != "4" || settledPayload.NameAdjustments != "1" ||
		settledPayload.FileOutcomes["downloaded_files"] != "1" ||
		settledPayload.DownloadConnectivity == nil || settledPayload.DownloadConnectivity.DownloadID != "dl-1" ||
		settledPayload.Failure == nil || settledPayload.Failure.Code != "unexpected" {
		t.Fatalf("transfer_settled = %+v", settledPayload)
	}
}

func TestEngineCloseFailureDoesNotOverridePrimaryFailure(t *testing.T) {
	closeErr := &engine.UnreleasedResourcesError{CacheBytes: 128}

	t.Run("share publication usage error", func(t *testing.T) {
		recorder := newFakeUserTrace(diaglog.RunStatus{})
		app := &App{
			Stderr: &bytes.Buffer{},
			openUserTrace: func(diaglog.Target, string, diaglog.RunOptions) (runTraceRecorder, error) {
				return recorder, nil
			},
		}
		runtime, err := app.newCommandRuntime(commandShare, testExactTraceOptions("share.ndjson"))
		if err != nil {
			t.Fatal(err)
		}
		code := reportShareResult(runtime, engine.TaskResult[engine.ShareResult]{}, errShareCapabilityEncoding, closeErr, "")
		runtime.Close()
		if code != ExitUsage {
			t.Fatalf("exit=%d want=%d", code, ExitUsage)
		}
	})

	t.Run("get source drift error", func(t *testing.T) {
		recorder := newFakeUserTrace(diaglog.RunStatus{})
		app := &App{
			Stderr: &bytes.Buffer{},
			openUserTrace: func(diaglog.Target, string, diaglog.RunOptions) (runTraceRecorder, error) {
				return recorder, nil
			},
		}
		runtime, err := app.newCommandRuntime(commandGet, testExactTraceOptions("get.ndjson"))
		if err != nil {
			t.Fatal(err)
		}
		partial, err := transfer.NewDirectTreeSettlement(transfer.DirectTreeSettlementPartial)
		if err != nil {
			t.Fatal(err)
		}
		receiveID, jobID := newGetReportingIDs(t)
		settled, err := engine.SettleReceive(engine.ReceiveSettlementInput{
			Result: transfer.JobResult{
				Outcome: transfer.DirectTreeOutcomePartial, Settlement: partial,
				SourceDriftFault: mustCLIFault(transferfault.NewSource(transferfault.ScopeFileLocal, transferfault.SourceRevisionChanged)),
			},
			Destination: t.TempDir(), Operation: receiveID, Job: jobID,
		})
		if err != nil {
			t.Fatal(err)
		}
		code := app.reportEngineReceive(settled, receiveReportContext{}, runtime, closeErr)
		runtime.Close()
		if code != ExitDrift {
			t.Fatalf("exit=%d want=%d", code, ExitDrift)
		}
	})
}

func TestObserveApplicationCloseRunsAndReportsOnce(t *testing.T) {
	var stderr bytes.Buffer
	app := &App{Stderr: &stderr}
	t.Cleanup(app.closeTerminalOutput)

	calls := 0
	boom := errors.New("retained test budget")
	closeEngine := app.observeApplicationClose(func() error {
		calls++
		return boom
	})
	if err := closeEngine(); !errors.Is(err, boom) {
		t.Fatalf("first close = %v, want %v", err, boom)
	}
	if err := closeEngine(); !errors.Is(err, boom) {
		t.Fatalf("second close = %v, want %v", err, boom)
	}
	if calls != 1 {
		t.Fatalf("close calls = %d, want 1", calls)
	}
	if count := strings.Count(stderr.String(), "wind: close application:"); count != 1 {
		t.Fatalf("close lines = %d, stderr=%q", count, stderr.String())
	}
}

func TestGetTaskCleanupCloseErrorHandling(t *testing.T) {
	settlement, err := transfer.NewDirectTreeSettlement(transfer.DirectTreeSettlementSuccess)
	if err != nil {
		t.Fatal(err)
	}
	successJob := transfer.JobResult{
		Outcome: transfer.DirectTreeOutcomeSuccess, Settlement: settlement, SucceededFiles: 1,
		Progress: transfer.ReceiveProgressSnapshot{
			Discovery: transfer.DiscoveryComplete, CountersExact: true,
			DiscoveredFiles: 1, DiscoveredBytes: 4, VerifiedBytes: 4,
			PublishedFiles: 1, PublishedBytes: 4,
			FileOutcomes: transfer.FileOutcomeSummary{DownloadedFiles: 1},
		},
	}
	const taskID engine.TaskID = "eng-1:1"
	runtimeErr := errors.New("udp socket close failed")
	taskCloseErr := &engine.TaskCleanupError{TaskID: taskID, Err: runtimeErr}
	outputIO, err := transferfault.NewOutput(transferfault.ScopeOutputPause, transferfault.OutputStateIO)
	if err != nil {
		t.Fatal(err)
	}
	retiredHandleErr, ok := output.SealFailure(
		transferfault.Wrap(outputIO, errors.New("close dirLock failed")),
		output.FailureDiagnostic{Stage: output.FailureClose, Fault: outputIO},
	)
	if !ok {
		t.Fatal("SealFailure returned false")
	}
	retiredHandleCloseErr := &engine.TaskCleanupError{TaskID: taskID, Err: retiredHandleErr}

	settleRetiredHandleSuccess := func(t *testing.T) engine.TaskCompletion[engine.ReceiveResult] {
		t.Helper()
		receiveID, jobID := newGetReportingIDs(t)
		retiredJob := successJob
		retiredJob.Outcome = transfer.DirectTreeOutcomePaused
		retiredJob.Settlement = transfer.DirectTreeSettlement{}
		retiredJob.SettlementFailure = retiredHandleErr
		retiredJob.SettlementFault = outputIO
		settled, err := engine.SettleReceive(engine.ReceiveSettlementInput{
			Result:      retiredJob,
			Retirement:  output.OperationRetired,
			Destination: filepath.Join(t.TempDir(), "project"),
			Operation:   receiveID,
			Job:         jobID,
			Elapsed:     time.Second,
		})
		if err != nil {
			t.Fatal(err)
		}
		return settled
	}

	settleSuccess := func(t *testing.T, withRuntimeCleanup bool) engine.TaskCompletion[engine.ReceiveResult] {
		t.Helper()
		receiveID, jobID := newGetReportingIDs(t)
		input := engine.ReceiveSettlementInput{
			Result:      successJob,
			Retirement:  output.OperationRetired,
			Destination: filepath.Join(t.TempDir(), "project"),
			Operation:   receiveID,
			Job:         jobID,
			Elapsed:     time.Second,
		}
		if withRuntimeCleanup {
			input.RuntimeCleanupError = runtimeErr
		}
		settled, err := engine.SettleReceive(input)
		if err != nil {
			t.Fatal(err)
		}
		return settled
	}

	for _, tc := range []struct {
		name            string
		completion      func(*testing.T) engine.TaskCompletion[engine.ReceiveResult]
		closeErr        error
		wantExit        int
		wantLevel       string
		wantStatus      string
		wantFailure     bool
		wantFailureCode string
		wantCleanup     bool
		wantCloseLine   bool
		present         []string
		absent          []string
	}{
		{
			name:        "task-only runtime cleanup closeErr keeps ExitOK green headline and suppresses duplicate close line",
			completion:  func(t *testing.T) engine.TaskCompletion[engine.ReceiveResult] { return settleSuccess(t, true) },
			closeErr:    taskCloseErr,
			wantExit:    ExitOK,
			wantLevel:   "warn",
			wantStatus:  "success",
			wantCleanup: true,
			present:     []string{"Download completed", "Cleanup warning: Could not finish closing transfer resources cleanly."},
			absent:      []string{"wind: close application:", "Download failed", "Reason:", "Cleanup also failed:"},
		},
		{
			name:        "post-retirement handle close error after OperationRetired keeps ExitOK green headline and suppresses duplicate close line",
			completion:  settleRetiredHandleSuccess,
			closeErr:    retiredHandleCloseErr,
			wantExit:    ExitOK,
			wantLevel:   "warn",
			wantStatus:  "success",
			wantCleanup: true,
			present:     []string{"Download completed", "Cleanup warning: Could not finish closing transfer resources cleanly."},
			absent:      []string{"wind: close application:", "Download failed", "Reason:", "Cleanup also failed:", "Inspect", "could not be updated safely", "destination is busy", "before retrying"},
		},
		{
			name:            "post-retirement handle close error joined with UnreleasedResourcesError fails closed as unexpected without blaming destination",
			completion:      settleRetiredHandleSuccess,
			closeErr:        errors.Join(retiredHandleCloseErr, &engine.UnreleasedResourcesError{CacheBytes: 4096}),
			wantExit:        ExitFailure,
			wantLevel:       "error",
			wantStatus:      "failed",
			wantFailure:     true,
			wantFailureCode: "unexpected",
			wantCleanup:     true,
			wantCloseLine:   true,
			present: []string{
				"wind: close application:",
				"4096 cached bytes",
				"Download failed",
				"Reason: An unexpected error occurred.",
				"Cleanup also failed: Could not finish closing transfer resources cleanly.",
			},
			absent: []string{"Download completed", "Cleanup warning:", "could not be updated safely", "destination is busy", "Check folder permissions"},
		},
		{
			name:            "post-retirement handle close error joined with plain structural close error strips self task cleanup before classifying primary failure",
			completion:      settleRetiredHandleSuccess,
			closeErr:        errors.Join(retiredHandleCloseErr, errors.New("receive capacity leak")),
			wantExit:        ExitFailure,
			wantLevel:       "error",
			wantStatus:      "failed",
			wantFailure:     true,
			wantFailureCode: "unexpected",
			wantCleanup:     true,
			wantCloseLine:   true,
			present: []string{
				"wind: close application:",
				"receive capacity leak",
				"Download failed",
				"Reason: An unexpected error occurred.",
				"Cleanup also failed: Could not finish closing transfer resources cleanly.",
			},
			absent: []string{"Download completed", "Cleanup warning:", "could not be updated safely", "destination is busy"},
		},
		{
			name:            "post-retirement handle close error joined with another task cleanup timeout reports the other task failure",
			completion:      settleRetiredHandleSuccess,
			closeErr:        errors.Join(retiredHandleCloseErr, &engine.TaskCleanupError{TaskID: "eng-1:99", Err: context.DeadlineExceeded}),
			wantExit:        ExitFailure,
			wantLevel:       "error",
			wantStatus:      "failed",
			wantFailure:     true,
			wantFailureCode: "deadline",
			wantCleanup:     true,
			wantCloseLine:   true,
			present: []string{
				"wind: close application:",
				"Download failed",
				"Reason: The operation timed out.",
				"Cleanup also failed: Could not finish closing transfer resources cleanly.",
			},
			absent: []string{"Download completed", "Cleanup warning:", "could not be updated safely", "destination is busy"},
		},
		{
			name:            "structural closeErr joined with task cleanup still fails closed",
			completion:      func(t *testing.T) engine.TaskCompletion[engine.ReceiveResult] { return settleSuccess(t, true) },
			closeErr:        errors.Join(taskCloseErr, &engine.UnreleasedResourcesError{CacheBytes: 4096}),
			wantExit:        ExitFailure,
			wantLevel:       "error",
			wantStatus:      "failed",
			wantFailure:     true,
			wantFailureCode: "unexpected",
			wantCleanup:     true,
			wantCloseLine:   true,
			present:         []string{"wind: close application:", "4096 cached bytes", "Download failed", "Reason: An unexpected error occurred.", "Cleanup also failed:"},
			absent:          []string{"Download completed", "Cleanup warning:"},
		},
		{
			name:          "task cleanup closeErr from another task fails closed",
			completion:    func(t *testing.T) engine.TaskCompletion[engine.ReceiveResult] { return settleSuccess(t, true) },
			closeErr:      &engine.TaskCleanupError{TaskID: "eng-1:99", Err: runtimeErr},
			wantExit:      ExitFailure,
			wantLevel:     "error",
			wantStatus:    "failed",
			wantFailure:   true,
			wantCleanup:   true,
			wantCloseLine: true,
			present:       []string{"wind: close application:", "Download failed", "Reason:", "Cleanup also failed:"},
			absent:        []string{"Download completed", "Cleanup warning:"},
		},
		{
			name:          "clean completion with unexpected task cleanup closeErr fails closed",
			completion:    func(t *testing.T) engine.TaskCompletion[engine.ReceiveResult] { return settleSuccess(t, false) },
			closeErr:      taskCloseErr,
			wantExit:      ExitFailure,
			wantLevel:     "error",
			wantStatus:    "failed",
			wantFailure:   true,
			wantCloseLine: true,
			present:       []string{"wind: close application:", "Download failed", "Reason:"},
			absent:        []string{"Download completed", "Cleanup warning:", "Cleanup also failed:"},
		},
		{
			name: "paused network failure with runtime cleanup keeps paused headline and suppresses duplicate close line",
			completion: func(t *testing.T) engine.TaskCompletion[engine.ReceiveResult] {
				receiveID, jobID := newGetReportingIDs(t)
				terminalTransport, err := transferfault.NewSession(transferfault.ScopeSessionTerminal, transferfault.SessionTransport)
				if err != nil {
					t.Fatal(err)
				}
				settled, err := engine.SettleReceive(engine.ReceiveSettlementInput{
					Result: transfer.JobResult{
						Outcome:          transfer.DirectTreeOutcomePaused,
						TerminationFault: terminalTransport,
						Progress: transfer.ReceiveProgressSnapshot{
							Discovery: transfer.DiscoveryComplete, CountersExact: true, RestartReusableBytes: 64,
						},
					},
					RuntimeCleanupError: runtimeErr,
					Destination:         filepath.Join(t.TempDir(), "project"),
					Operation:           receiveID,
					Job:                 jobID,
				})
				if err != nil {
					t.Fatal(err)
				}
				return settled
			},
			closeErr:    taskCloseErr,
			wantExit:    ExitNetwork,
			wantLevel:   "warn",
			wantStatus:  "paused",
			wantFailure: true,
			wantCleanup: true,
			present:     []string{"Download paused", "Reason:", "Cleanup also failed: Could not finish closing transfer resources cleanly."},
			absent:      []string{"wind: close application:", "Download failed", "Cleanup warning:"},
		},
		{
			name: "partial missing selection with runtime cleanup keeps partial headline and suppresses duplicate close line",
			completion: func(t *testing.T) engine.TaskCompletion[engine.ReceiveResult] {
				receiveID, jobID := newGetReportingIDs(t)
				partial, err := transfer.NewDirectTreeSettlement(transfer.DirectTreeSettlementPartial)
				if err != nil {
					t.Fatal(err)
				}
				settled, err := engine.SettleReceive(engine.ReceiveSettlementInput{
					Result: transfer.JobResult{
						Outcome:                    transfer.DirectTreeOutcomePartial,
						Settlement:                 partial,
						SelectionFailureReason:     transfer.SelectionFailureTargetMissing,
						SelectionResolutionFailure: transfer.ErrSelectionTargetMissing,
						MissingSelections:          []transfer.MissingSelection{{Path: "src/nope"}},
						Progress:                   transfer.ReceiveProgressSnapshot{Discovery: transfer.DiscoveryComplete, CountersExact: true},
					},
					RuntimeCleanupError: runtimeErr,
					Destination:         filepath.Join(t.TempDir(), "project"),
					Operation:           receiveID,
					Job:                 jobID,
				})
				if err != nil {
					t.Fatal(err)
				}
				return settled
			},
			closeErr:    taskCloseErr,
			wantExit:    ExitUsage,
			wantLevel:   "warn",
			wantStatus:  "partial",
			wantFailure: true,
			wantCleanup: true,
			present:     []string{"Download finished partially", "Reason:", "Cleanup also failed: Could not finish closing transfer resources cleanly."},
			absent:      []string{"wind: close application:", "Download failed", "Cleanup warning:"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stderr := &bytes.Buffer{}
			recorder := newFakeUserTrace(diaglog.RunStatus{})
			app := &App{
				Stderr: stderr,
				terminalCapabilities: terminalcanvas.CapabilityProviderFunc(func() terminalcanvas.Capabilities {
					return terminalcanvas.Capabilities{Columns: 500}
				}),
				openUserTrace: func(diaglog.Target, string, diaglog.RunOptions) (runTraceRecorder, error) {
					return recorder, nil
				},
			}
			t.Cleanup(app.closeTerminalOutput)

			runtime, err := app.newCommandRuntime(commandGet, testExactTraceOptions(filepath.Join(t.TempDir(), "get.ndjson")))
			if err != nil {
				t.Fatal(err)
			}
			settled := tc.completion(t)
			if !settled.Settlement.Valid() {
				t.Fatalf("invalid receive completion settlement: %+v", settled.Settlement)
			}
			closeEngine := app.newObservedApplicationClose(func() error { return tc.closeErr })
			closeErr := closeEngine.CloseFiltered(func(err error) bool {
				return isAlreadyReportedReceiveCleanupCloseErr(err, taskID, settled)
			})
			_ = closeEngine.Close()
			code := app.reportReceiveTask(
				engine.TaskResult[engine.ReceiveResult]{Completion: settled},
				receiveReportContext{outputDirectory: settled.Value.Destination, taskID: taskID},
				runtime,
				closeErr,
			)
			runtime.Close()

			if code != tc.wantExit {
				t.Fatalf("exit=%d want=%d stderr=%q", code, tc.wantExit, stderr.String())
			}
			outputText := stderr.String()
			assertContainsAndExcludes(t, outputText, tc.present, tc.absent)
			if gotClose := strings.Contains(outputText, "wind: close application:"); gotClose != tc.wantCloseLine {
				t.Fatalf("close line present=%v want=%v stderr=%q", gotClose, tc.wantCloseLine, outputText)
			}
			if tc.wantFailure && tc.wantCleanup {
				reasonIdx := strings.Index(outputText, "Reason:")
				cleanupIdx := strings.Index(outputText, "Cleanup also failed:")
				if reasonIdx < 0 || cleanupIdx < 0 || reasonIdx >= cleanupIdx {
					t.Fatalf("Cleanup also failed must follow Reason: %q", outputText)
				}
			}

			found := false
			for _, rec := range recorder.recorded() {
				if rec.Event != "transfer_settled" {
					continue
				}
				found = true
				if rec.Level != tc.wantLevel {
					t.Fatalf("transfer_settled level=%q want=%q", rec.Level, tc.wantLevel)
				}
				var payload struct {
					ResultStatus   string                 `json:"result_status"`
					ExitCode       int                    `json:"exit_code"`
					Failure        *struct{ Code string } `json:"failure"`
					CleanupFailure *struct{ Code string } `json:"cleanup_failure"`
				}
				decodeRecordPayload(t, rec.Payload, &payload)
				if payload.ResultStatus != tc.wantStatus || payload.ExitCode != tc.wantExit ||
					(payload.Failure != nil) != tc.wantFailure || (payload.CleanupFailure != nil) != tc.wantCleanup {
					t.Fatalf("transfer_settled payload = %+v", payload)
				}
				if tc.wantFailureCode != "" && (payload.Failure == nil || payload.Failure.Code != tc.wantFailureCode) {
					t.Fatalf("transfer_settled failure = %+v, want code %q", payload.Failure, tc.wantFailureCode)
				}
			}
			if !found {
				t.Fatal("transfer_settled missing from trace")
			}
		})
	}
}

func TestGetOutcomeCancelledNeverExitsOK(t *testing.T) {
	receiveID, jobID := newGetReportingIDs(t)
	runtimeErr := errors.New("udp socket close failed")

	for _, tc := range []struct {
		name      string
		withJob   bool
		err       error
		wantEvent string
	}{
		{name: "zero job with context.Canceled and cleanup error", withJob: false, err: context.Canceled, wantEvent: "command_failed"},
		{name: "zero job with nil Err and cleanup error", withJob: false, err: nil, wantEvent: "command_failed"},
		{name: "active job with context.Canceled and cleanup error", withJob: true, err: context.Canceled, wantEvent: "transfer_settled"},
		{name: "active job with nil Err and cleanup error", withJob: true, err: nil, wantEvent: "transfer_settled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stderr := &bytes.Buffer{}
			recorder := newFakeUserTrace(diaglog.RunStatus{})
			app := &App{
				Stderr: stderr,
				terminalCapabilities: terminalcanvas.CapabilityProviderFunc(func() terminalcanvas.Capabilities {
					return terminalcanvas.Capabilities{Columns: 500}
				}),
				openUserTrace: func(diaglog.Target, string, diaglog.RunOptions) (runTraceRecorder, error) {
					return recorder, nil
				},
			}
			t.Cleanup(app.closeTerminalOutput)

			runtime, err := app.newCommandRuntime(commandGet, testExactTraceOptions(filepath.Join(t.TempDir(), "get.ndjson")))
			if err != nil {
				t.Fatal(err)
			}
			outDir := t.TempDir()
			val := engine.ReceiveResult{
				Operation:    receiveID,
				Destination:  outDir,
				CleanupScope: engine.ReceiveCleanupRuntime,
			}
			if tc.withJob {
				val.Job = jobID
			}
			completion := engine.TaskCompletion[engine.ReceiveResult]{
				Outcome:      engine.OutcomeCancelled,
				FailureClass: engine.FailureNone,
				Err:          tc.err,
				CleanupError: runtimeErr,
				CleanupClass: engine.FailureLocal,
				Value:        val,
			}
			if !completion.Settlement.Valid() {
				t.Fatalf("invalid cancelled settlement: %+v", completion.Settlement)
			}
			code := app.reportEngineReceive(completion, receiveReportContext{outputDirectory: outDir}, runtime, nil)
			runtime.Close()

			if code != ExitFailure {
				t.Fatalf("exit=%d want=%d stderr=%q", code, ExitFailure, stderr.String())
			}
			outputText := stderr.String()
			assertContainsAndExcludes(t, outputText,
				[]string{"The operation was interrupted.", "Cleanup also failed: Could not finish closing transfer resources cleanly."},
				[]string{"Download completed", "Cleanup warning:"},
			)
			found := false
			for _, rec := range recorder.recorded() {
				if rec.Event != tc.wantEvent {
					continue
				}
				found = true
				var payload struct {
					ExitCode int `json:"exit_code"`
					Failure  *struct {
						Code string `json:"code"`
					} `json:"failure"`
					CleanupFailure *struct {
						Code string `json:"code"`
					} `json:"cleanup_failure"`
				}
				decodeRecordPayload(t, rec.Payload, &payload)
				if payload.ExitCode != ExitFailure || payload.Failure == nil || payload.Failure.Code != "canceled" ||
					payload.CleanupFailure == nil || payload.CleanupFailure.Code != "unexpected" {
					t.Fatalf("%s payload = %+v", tc.wantEvent, payload)
				}
			}
			if !found {
				t.Fatalf("%s missing from trace", tc.wantEvent)
			}
		})
	}
}

func leakCatalogBudget(t *testing.T, process *catalog.BudgetAccount) {
	t.Helper()
	shareBudget, err := catalog.NewBudgetAccount("leak-share", catalog.DefaultShareBudgetLimits())
	if err != nil {
		t.Fatal(err)
	}
	sessionBudget, err := catalog.NewBudgetAccount("leak-session", catalog.DefaultSessionBudgetLimits())
	if err != nil {
		t.Fatal(err)
	}
	reservation, err := catalog.ReserveHierarchy(
		catalog.BudgetHierarchy{Process: process, Share: shareBudget, Session: sessionBudget},
		catalog.ResourceUsage{Entries: 1, MemoryBytes: 64},
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(reservation.Release)
}

type cancelOnWriteBuffer struct {
	buf    *bytes.Buffer
	cancel context.CancelFunc
}

func (w *cancelOnWriteBuffer) Write(p []byte) (int, error) {
	n, err := w.buf.Write(p)
	w.cancel()
	return n, err
}

type blockingReadyRelays struct {
	cliShareRelays
	waitReadyEntered chan struct{}
}

func (relays *blockingReadyRelays) WaitReady(ctx context.Context) error {
	close(relays.waitReadyEntered)
	<-ctx.Done()
	return ctx.Err()
}

type preparedSenderAdapter struct {
	*liveshare.PreparedSender
}

func (a preparedSenderAdapter) NewRuntimeFactory(config liveshare.RuntimeFactoryConfig) (engine.ShareSessionFactory, error) {
	return a.PreparedSender.NewRuntimeFactory(config)
}
