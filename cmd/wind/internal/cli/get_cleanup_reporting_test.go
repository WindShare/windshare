package cli

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/windshare/windshare/cmd/wind/internal/terminalcanvas"
	transferfault "github.com/windshare/windshare/core/transfer/fault"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/internal/diaglog"
	v2 "github.com/windshare/windshare/relay/protocol/v2"
	"github.com/windshare/windshare/transport/relayv2"
)

func TestReceiveCleanupScopeExitCodeAndTerminalTrace(t *testing.T) {
	operation, jobID := newGetReportingIDs(t)
	sourceDriftErr := engine.ReceiveFailure{Fault: mustCLIFault(transferfault.NewSource(transferfault.ScopeFileLocal, transferfault.SourceRevisionChanged))}

	for _, tc := range []struct {
		name            string
		withJob         bool
		outcome         engine.Outcome
		class           engine.FailureClass
		err             error
		cleanupErr      error
		cleanupScope    engine.ReceiveCleanupScope
		recovery        engine.ReceiveRecoveryOutcome
		wantExit        int
		wantEvent       string
		wantPrimaryLead string
		wantCleanupLine string
		wantCleanupCode string
	}{
		{
			name:            "runtime cleanup with network failure keeps ExitNetwork and records transfer_settled cleanup_failure",
			withJob:         true,
			outcome:         engine.OutcomePaused,
			class:           engine.FailureNetwork,
			err:             &relayv2.RelayError{Code: v2.ErrorAccessDenied},
			cleanupErr:      errors.New("udp socket close failed"),
			cleanupScope:    engine.ReceiveCleanupRuntime,
			recovery:        engine.ReceiveRecoveryOutcome{Retention: engine.ReceiveRetentionCheckpoints, Reason: engine.ReceiveRecoveryTransferFailure},
			wantExit:        ExitNetwork,
			wantEvent:       "transfer_settled",
			wantPrimaryLead: "Reason:",
			wantCleanupLine: "Cleanup also failed: Could not finish closing transfer resources cleanly.",
			wantCleanupCode: "unexpected",
		},
		{
			name:            "runtime cleanup with source drift keeps ExitDrift and records transfer_settled cleanup_failure",
			withJob:         true,
			outcome:         engine.OutcomePartial,
			class:           engine.FailureSourceDrift,
			err:             sourceDriftErr,
			cleanupErr:      errors.New("udp socket close failed"),
			cleanupScope:    engine.ReceiveCleanupRuntime,
			recovery:        engine.ReceiveRecoveryOutcome{Retention: engine.ReceiveRetentionDiscarded, Reason: engine.ReceiveRecoveryTransferFailure, SourceDrift: engine.ReceiveSourceDriftExhausted},
			wantExit:        ExitDrift,
			wantEvent:       "transfer_settled",
			wantPrimaryLead: "Reason:",
			wantCleanupLine: "Cleanup also failed: Could not finish closing transfer resources cleanly.",
			wantCleanupCode: "unexpected",
		},
		{
			name:            "output cleanup requiring inspection fails closed with ExitFailure and records transfer_settled cleanup_failure",
			withJob:         true,
			outcome:         engine.OutcomeFailed,
			class:           engine.FailureNetwork,
			err:             &relayv2.RelayError{Code: v2.ErrorAccessDenied},
			cleanupErr:      context.DeadlineExceeded,
			cleanupScope:    engine.ReceiveCleanupOutput,
			recovery:        engine.ReceiveRecoveryOutcome{Retention: engine.ReceiveRetentionCheckpoints, Reason: engine.ReceiveRecoveryTransferFailure}.WithInspectionRequired(),
			wantExit:        ExitFailure,
			wantEvent:       "transfer_settled",
			wantPrimaryLead: "Reason:",
			wantCleanupLine: "Cleanup also failed: Cleaning up temporary files timed out.",
			wantCleanupCode: "deadline",
		},
		{
			name:            "zero-job preparation failure with runtime cleanup keeps ExitUsage and records command_failed cleanup_failure",
			withJob:         false,
			outcome:         engine.OutcomeFailed,
			class:           engine.FailureUsage,
			err:             engine.ReceiveFailure{Local: engine.ReceiveLocalSelectionMissing},
			cleanupErr:      errors.New("udp socket close failed"),
			cleanupScope:    engine.ReceiveCleanupRuntime,
			recovery:        engine.ReceiveRecoveryOutcome{Retention: engine.ReceiveRetentionNone, Reason: engine.ReceiveRecoverySelectionMissing},
			wantExit:        ExitUsage,
			wantEvent:       "command_failed",
			wantPrimaryLead: "Error:",
			wantCleanupLine: "Cleanup also failed: Could not finish closing transfer resources cleanly.",
			wantCleanupCode: "unexpected",
		},
		{
			name:            "zero-job preparation failure requiring inspection fails closed and orders cleanup after Error",
			withJob:         false,
			outcome:         engine.OutcomeFailed,
			class:           engine.FailureUsage,
			err:             engine.ReceiveFailure{Local: engine.ReceiveLocalSelectionMissing},
			cleanupErr:      errors.New("authority close failed"),
			cleanupScope:    engine.ReceiveCleanupOutput,
			recovery:        engine.ReceiveRecoveryOutcome{Retention: engine.ReceiveRetentionNone, Reason: engine.ReceiveRecoverySelectionMissing}.WithInspectionRequired(),
			wantExit:        ExitFailure,
			wantEvent:       "command_failed",
			wantPrimaryLead: "Error:",
			wantCleanupLine: "Cleanup also failed: An unexpected error occurred while cleaning up temporary files.",
			wantCleanupCode: "unexpected",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app, stderr := newSourceDriftReportingApp(t)
			trace := newFakeUserTrace(diaglog.RunStatus{})
			app.openUserTrace = func(diaglog.Target, string, diaglog.RunOptions) (runTraceRecorder, error) {
				return trace, nil
			}
			runtime, err := app.newCommandRuntime(commandGet, testExactTraceOptions(filepath.Join(t.TempDir(), "get.ndjson")))
			if err != nil {
				t.Fatal(err)
			}
			outDir := t.TempDir()
			val := engine.ReceiveResult{
				Operation:    operation,
				Destination:  outDir,
				Recovery:     tc.recovery,
				CleanupScope: tc.cleanupScope,
			}
			if tc.withJob {
				val.Job = jobID
				val.Transfer = pausedPartialJob(512)
			}
			completion := engine.TaskCompletion[engine.ReceiveResult]{
				Outcome:      tc.outcome,
				FailureClass: tc.class,
				Err:          tc.err,
				CleanupError: tc.cleanupErr,
				CleanupClass: engine.FailureLocal,
				Value:        val,
			}
			if !completion.Settlement.Valid() || completion.LocalCleanupError() == nil {
				t.Fatalf("invalid receive completion settlement: %+v", completion.Settlement)
			}
			code := app.reportEngineReceive(completion, receiveReportContext{outputDirectory: outDir}, runtime, nil)
			runtime.Close()
			output := stderr.String()
			if code != tc.wantExit {
				t.Fatalf("exit=%d want=%d stderr=%q", code, tc.wantExit, output)
			}
			primaryIdx := strings.Index(output, tc.wantPrimaryLead)
			cleanupIdx := strings.Index(output, tc.wantCleanupLine)
			if primaryIdx < 0 || cleanupIdx < 0 || primaryIdx >= cleanupIdx {
				t.Fatalf("scoped cleanup %q must follow %q: %q", tc.wantCleanupLine, tc.wantPrimaryLead, output)
			}
			foundTerminal := false
			for _, rec := range trace.recorded() {
				if rec.Event != tc.wantEvent {
					continue
				}
				foundTerminal = true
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
				if payload.ExitCode != tc.wantExit || payload.Failure == nil ||
					payload.CleanupFailure == nil || payload.CleanupFailure.Code != tc.wantCleanupCode {
					t.Fatalf("%s payload = %+v", tc.wantEvent, payload)
				}
			}
			if !foundTerminal {
				t.Fatalf("missing terminal %s trace record: %+v", tc.wantEvent, trace.recorded())
			}
		})
	}
}

func TestSoleOutputCleanupFailureRendersScopedCopyAndTraceContract(t *testing.T) {
	receiveID, jobID := newGetReportingIDs(t)
	outputBusy, err := transferfault.NewOutput(transferfault.ScopeOutputPause, transferfault.OutputFileAlreadyActive)
	if err != nil {
		t.Fatal(err)
	}
	busyCleanupErr := transferfault.Wrap(outputBusy, errors.New("sharing violation on .windshare-tmp"))

	for _, tc := range []struct {
		name            string
		withJob         bool
		cleanupErr      error
		wantEvent       string
		wantText        string
		wantFailureCode string
		wantCleanupCode string
	}{
		{
			name:            "active job sole output cleanup failure keeps transfer_settled failure nil and uses Reason line",
			withJob:         true,
			cleanupErr:      busyCleanupErr,
			wantEvent:       "transfer_settled",
			wantText:        "Reason: Some temporary files are still in use. Close any program holding them open before cleaning up.",
			wantCleanupCode: "output_busy",
		},
		{
			name:            "zero job sole output cleanup failure satisfies command_failed schema with cleanup-scoped Error text",
			withJob:         false,
			cleanupErr:      context.DeadlineExceeded,
			wantEvent:       "command_failed",
			wantText:        "Error: Cleaning up temporary files timed out.",
			wantFailureCode: "deadline",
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
			outDir := t.TempDir()
			val := engine.ReceiveResult{
				Operation:    receiveID,
				Destination:  outDir,
				CleanupScope: engine.ReceiveCleanupOutput,
				Recovery: engine.ReceiveRecoveryOutcome{
					Retention: engine.ReceiveRetentionCleanupPending,
					Reason:    engine.ReceiveRecoveryTransferCompleted,
				}.WithInspectionRequired(),
			}
			if tc.withJob {
				val.Job = jobID
			}
			completion := engine.TaskCompletion[engine.ReceiveResult]{
				Outcome:      engine.OutcomeFailed,
				FailureClass: engine.FailureLocal,
				CleanupError: tc.cleanupErr,
				CleanupClass: engine.FailureLocal,
				Value:        val,
			}
			code := app.reportEngineReceive(completion, receiveReportContext{outputDirectory: outDir}, runtime, nil)
			runtime.Close()

			if code != ExitFailure {
				t.Fatalf("exit=%d want=%d stderr=%q", code, ExitFailure, stderr.String())
			}
			assertContainsAndExcludes(t, stderr.String(),
				[]string{tc.wantText},
				[]string{"Cleanup also failed:", "Cleanup warning:", "before retrying", "Download completed"},
			)

			found := false
			for _, rec := range recorder.recorded() {
				if rec.Event != tc.wantEvent {
					continue
				}
				found = true
				var payload struct {
					ExitCode       int                    `json:"exit_code"`
					Failure        *struct{ Code string } `json:"failure"`
					CleanupFailure *struct{ Code string } `json:"cleanup_failure"`
				}
				decodeRecordPayload(t, rec.Payload, &payload)
				gotFailure := ""
				if payload.Failure != nil {
					gotFailure = payload.Failure.Code
				}
				gotCleanup := ""
				if payload.CleanupFailure != nil {
					gotCleanup = payload.CleanupFailure.Code
				}
				if payload.ExitCode != ExitFailure || gotFailure != tc.wantFailureCode || gotCleanup != tc.wantCleanupCode {
					t.Fatalf("%s payload = %+v, want failure=%q cleanup=%q", tc.wantEvent, payload, tc.wantFailureCode, tc.wantCleanupCode)
				}
			}
			if !found {
				t.Fatalf("%s missing from trace", tc.wantEvent)
			}
		})
	}
}
