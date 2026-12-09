package cli

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/core/transfer"
	transferfault "github.com/windshare/windshare/core/transfer/fault"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/output"
	"github.com/windshare/windshare/internal/diaglog"
	v2 "github.com/windshare/windshare/relay/protocol/v2"
	"github.com/windshare/windshare/transport/relayv2"
)

func missingSelectionFixture() receiveSelection {
	return receiveSelection{
		paths: []string{"src/a", "src/nope"},
		typed: []string{"src/a", "src/nope"},
	}
}

func finishedMissingSelectionJob(t *testing.T) transfer.JobResult {
	t.Helper()
	partial, err := transfer.NewDirectTreeSettlement(transfer.DirectTreeSettlementPartial)
	if err != nil {
		t.Fatal(err)
	}
	return transfer.JobResult{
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
}

func pausedPartialJob(reusableBytes uint64) transfer.JobResult {
	return transfer.JobResult{
		Outcome: transfer.DirectTreeOutcomePaused,
		Progress: transfer.ReceiveProgressSnapshot{
			Discovery:            transfer.DiscoveryComplete,
			CountersExact:        true,
			RestartReusableBytes: reusableBytes,
		},
	}
}

func reportReceiveCompletion(
	t *testing.T,
	completion engine.TaskCompletion[engine.ReceiveResult],
	selection receiveSelection,
) (int, string) {
	t.Helper()
	// Guard against hand-crafted CLI test fixtures drifting from the orthogonal
	// task.Settlement contract enforced by the engine.
	if !completion.Settlement.Valid() {
		t.Fatalf("invalid receive completion settlement: %+v", completion.Settlement)
	}
	outDir := completion.Value.Destination
	if outDir == "" {
		outDir = t.TempDir()
		completion.Value.Destination = outDir
	}
	app, stderr := newSourceDriftReportingApp(t)
	runtime, err := app.newCommandRuntime(commandGet, observationOptions{})
	if err != nil {
		t.Fatal(err)
	}
	code := app.reportEngineReceive(completion, receiveReportContext{
		selection:       selection,
		outputDirectory: outDir,
	}, runtime, nil)
	runtime.Close()
	return code, stderr.String()
}

func reportSettledReceive(
	t *testing.T,
	input engine.ReceiveSettlementInput,
	overrideRetention *engine.ReceiveProgressRetention,
	selection receiveSelection,
) (int, string, receivecontract.OperationID) {
	t.Helper()
	operation, jobID := newGetReportingIDs(t)
	if input.Operation.IsZero() {
		input.Operation = operation
	}
	if input.Job.IsZero() {
		input.Job = jobID
	}
	if input.Destination == "" {
		input.Destination = t.TempDir()
	}
	settled, err := engine.SettleReceive(input)
	if err != nil {
		t.Fatal(err)
	}
	if overrideRetention != nil {
		settled.Value.Recovery.Retention = *overrideRetention
	}
	code, stderr := reportReceiveCompletion(t, settled, selection)
	return code, stderr, input.Operation
}

// assertResumeCommandContract verifies the core CLI recovery command invariant:
// retained non-retryable or inspection-gated operations expose list/discard with
// the owned operation ID (never unconditional retry), while retired/unowned
// outcomes suppress all wind resume commands.
func assertResumeCommandContract(
	t *testing.T,
	output string,
	operation receivecontract.OperationID,
	expectRetainedCleanup bool,
) {
	t.Helper()
	if expectRetainedCleanup {
		assertContainsAndExcludes(t, output, []string{
			fmt.Sprintf("%x", operation.Bytes()),
			"wind resume list -o",
			"wind resume discard -o",
		}, []string{
			"wind resume retry",
		})
		return
	}
	assertContainsAndExcludes(t, output, nil, []string{"wind resume"})
}

func TestMissingSelectionAutoRetireReporting(t *testing.T) {
	finishedJob := finishedMissingSelectionJob(t)
	selection := missingSelectionFixture()

	unfinishedJob := func(reusableBytes uint64) transfer.JobResult {
		job := finishedJob
		job.Progress.DiscoveredFiles = 2
		job.Progress.DiscoveredBytes = 256
		job.Progress.RestartReusableBytes = reusableBytes
		job.Progress.FileOutcomes.PausedFiles = 1
		return job
	}

	retentionNone := engine.ReceiveRetentionNone
	retentionDiscarded := engine.ReceiveRetentionDiscarded
	retentionCheckpoints := engine.ReceiveRetentionCheckpoints

	for _, tc := range []struct {
		name           string
		input          engine.ReceiveSettlementInput
		retention      *engine.ReceiveProgressRetention
		wantExit       int
		expectRetained bool
		present        []string
		absent         []string
	}{
		{
			name:      "retired finished selection reports missing paths without discard or saved-partials noise",
			input:     engine.ReceiveSettlementInput{Result: finishedJob},
			retention: &retentionNone,
			wantExit:  ExitUsage,
			present:   []string{"Not found in this share:", `--only "src/nope"`, "wind get", "Download finished partially"},
			absent:    []string{"Saved partials", "output was discarded"},
		},
		{
			name:      "unfinished selection stopped by sender reports discard notice and missing paths",
			input:     engine.ReceiveSettlementInput{Result: unfinishedJob(0), RuntimeError: testPeerStoppedError(t)},
			retention: &retentionDiscarded,
			wantExit:  ExitUsage,
			present:   []string{"output was discarded", "Not found in this share:", `--only "src/nope"`, "Download stopped"},
			absent:    []string{"Saved partials"},
		},
		{
			// Mirror settleRetainedOutput skipping auto-retire when NeedsInspection() is true.
			name:           "teardown cleanup error retains checkpoints and cleanup commands without retry",
			input:          engine.ReceiveSettlementInput{Result: finishedJob, OutputCleanupError: errors.New("teardown cleanup failed")},
			retention:      &retentionCheckpoints,
			wantExit:       ExitFailure,
			expectRetained: true,
			present: []string{
				"Not found in this share:", `--only "src/nope"`, "Inspect", "scratch directory",
				"Cleanup also failed: An unexpected error occurred.",
				"The selected content was not found.",
			},
			absent: []string{"Saved partials", "before retrying", "output was discarded", "unfinished output"},
		},
		{
			name:           "unfinished mixed selection retains cleanup commands without saved partials",
			input:          engine.ReceiveSettlementInput{Result: unfinishedJob(64)},
			retention:      &retentionCheckpoints,
			wantExit:       ExitUsage,
			expectRetained: true,
			present:        []string{"Not found in this share:", `--only "src/nope"`, "wind get", "unfinished output"},
			absent:         []string{"Saved partials", "output was discarded"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, stderr, operation := reportSettledReceive(t, tc.input, tc.retention, selection)
			if code != tc.wantExit {
				t.Fatalf("exit=%d want=%d stderr=%q", code, tc.wantExit, stderr)
			}
			assertContainsAndExcludes(t, stderr, tc.present, tc.absent)
			assertResumeCommandContract(t, stderr, operation, tc.expectRetained)
		})
	}

	// Verify cleanup-pending and post-retire close failures, including opaque
	// node-ID selections (nil missing paths) so CLI never infers retryability
	// from MissingSelectionPaths presence.
	closeErr := errors.New("authority close failed")
	for _, tc := range []struct {
		name           string
		retention      engine.ReceiveProgressRetention
		inspect        bool
		missing        []string
		expectRetained bool
		present        []string
		absent         []string
	}{
		{
			name:           "failed auto-retire keeps missing paths alongside cleanup-pending commands",
			retention:      engine.ReceiveRetentionCleanupPending,
			missing:        []string{"src/nope"},
			expectRetained: true,
			present: []string{
				"Not found in this share:", `--only "src/nope"`, "Scratch directory cleanup did not finish", "Inspect", "scratch directory",
				"Cleanup also failed: An unexpected error occurred.", "The selected content was not found.",
			},
			absent: []string{"Saved partials", "before retrying", "Unfinished output", "unfinished output", "removing saved progress"},
		},
		{
			name:      "post-retire close failure on path selection omits discard and retry claims",
			retention: engine.ReceiveRetentionNone,
			inspect:   true,
			missing:   []string{"src/nope"},
			present: []string{
				"Not found in this share:", `--only "src/nope"`, "Inspect",
				"Cleanup also failed: An unexpected error occurred.", "The selected content was not found.",
			},
			absent: []string{"output was discarded", "Saved partials", "before retrying", "removing saved progress"},
		},
		{
			name:      "post-retire close failure on opaque node-ID selection omits missing paths and retry claims",
			retention: engine.ReceiveRetentionNone,
			inspect:   true,
			missing:   nil,
			present: []string{
				"Inspect",
				"Cleanup also failed: An unexpected error occurred.", "The selected content was not found.",
			},
			absent: []string{"Not found in this share:", "output was discarded", "Saved partials", "before retrying", "removing saved progress"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			operation, jobID := newGetReportingIDs(t)
			job := finishedJob
			job.MissingSelectionPaths = tc.missing
			rec := engine.ReceiveRecoveryOutcome{
				Retention: tc.retention,
				Reason:    engine.ReceiveRecoverySelectionMissing,
			}
			if tc.inspect {
				rec = rec.WithInspectionRequired()
			}
			code, stderr := reportReceiveCompletion(t, engine.TaskCompletion[engine.ReceiveResult]{
				Outcome:      engine.OutcomeFailed,
				FailureClass: engine.FailureUsage,
				Err:          engine.ReceiveFailure{Local: engine.ReceiveLocalSelectionMissing},
				CleanupError: closeErr,
				CleanupClass: engine.FailureLocal,
				Value: engine.ReceiveResult{
					Operation:             operation,
					Job:                   jobID,
					Transfer:              job,
					MissingSelectionPaths: tc.missing,
					Recovery:              rec,
				},
			}, selection)
			if code != ExitFailure {
				t.Fatalf("exit=%d want=%d stderr=%q", code, ExitFailure, stderr)
			}
			assertContainsAndExcludes(t, stderr, tc.present, tc.absent)
			assertResumeCommandContract(t, stderr, operation, tc.expectRetained)
		})
	}
}

func TestReceiveRecoveryReportingInvariants(t *testing.T) {
	finishedJob := finishedMissingSelectionJob(t)
	selection := missingSelectionFixture()
	closeErr := errors.New("authority close failed")
	sourceDriftErr := engine.ReceiveFailure{Fault: mustCLIFault(transferfault.NewSource(transferfault.ScopeFileLocal, transferfault.SourceRevisionChanged))}

	// Engine policy tests cover RetryableAfterInspection across every RecoveryReason;
	// this matrix focuses on each distinct CLI reporting branch and safety invariant.
	for _, tc := range []struct {
		name           string
		class          engine.FailureClass
		err            error
		cleanupErr     error
		unowned        bool
		job            transfer.JobResult
		missing        []string
		selection      receiveSelection
		recovery       engine.ReceiveRecoveryOutcome
		wantExit       int
		expectRetained bool
		present        []string
		absent         []string
	}{
		{
			name:           "retryable inspection with owned checkpoints bridges saved partials and cleanup commands",
			cleanupErr:     closeErr,
			job:            pausedPartialJob(512),
			recovery:       engine.ReceiveRecoveryOutcome{Retention: engine.ReceiveRetentionCheckpoints, Reason: engine.ReceiveRecoveryTransferFailure}.WithInspectionRequired(),
			wantExit:       ExitFailure,
			expectRetained: true,
			present:        []string{"Saved partials: 512 B.", "Inspect", "before retrying", "removing saved progress", "An unexpected error occurred."},
			absent:         []string{"Cleanup also failed:"},
		},
		{
			name:       "retryable inspection without owned operation keeps retry-only lead-in",
			cleanupErr: closeErr,
			unowned:    true,
			recovery:   engine.ReceiveRecoveryOutcome{Retention: engine.ReceiveRetentionCheckpoints, Reason: engine.ReceiveRecoveryTransferFailure}.WithInspectionRequired(),
			wantExit:   ExitFailure,
			present:    []string{"Inspect", "before retrying", "An unexpected error occurred."},
			absent:     []string{"removing saved progress", "Cleanup also failed:"},
		},
		{
			name:           "non-idle network failure requiring inspection without cleanup error fails closed",
			class:          engine.FailureNetwork,
			err:            &relayv2.RelayError{Code: v2.ErrorAccessDenied},
			job:            pausedPartialJob(512),
			recovery:       engine.ReceiveRecoveryOutcome{Retention: engine.ReceiveRetentionCheckpoints, Reason: engine.ReceiveRecoveryTransferFailure}.WithInspectionRequired(),
			wantExit:       ExitFailure,
			expectRetained: true,
			present:        []string{"Saved partials: 512 B.", "Inspect", "before retrying", "removing saved progress", "Relay access was denied."},
			absent:         []string{"Cleanup also failed:"},
		},
		{
			name:           "non-retryable contract failure with retained checkpoints avoids saved partials and retry",
			err:            engine.ErrInvalidReceiveResult,
			job:            pausedPartialJob(512),
			recovery:       engine.ReceiveRecoveryOutcome{Retention: engine.ReceiveRetentionCheckpoints, Reason: engine.ReceiveRecoveryContractFailure},
			wantExit:       ExitFailure,
			expectRetained: true,
			present:        []string{"Inspect"},
			absent:         []string{"Saved partials", "before retrying", "Cleanup also failed:"},
		},
		{
			name:       "non-retryable terminal close failure without retained output avoids retry and discard claims",
			cleanupErr: closeErr,
			job:        finishedJob,
			recovery:   engine.ReceiveRecoveryOutcome{Retention: engine.ReceiveRetentionNone, Reason: engine.ReceiveRecoveryTransferCompleted}.WithInspectionRequired(),
			wantExit:   ExitFailure,
			present:    []string{"Inspect", "An unexpected error occurred."},
			absent:     []string{"before retrying", "removing saved progress", "output was discarded", "Saved partials", "Cleanup also failed:"},
		},
		{
			name:           "invalid request with retained checkpoints reports cleanup commands without saved partials",
			class:          engine.FailureUsage,
			err:            engine.ReceiveFailure{Code: engine.ReceiveFailureInvalidInput},
			job:            pausedPartialJob(512),
			recovery:       engine.ReceiveRecoveryOutcome{Retention: engine.ReceiveRetentionCheckpoints, Reason: engine.ReceiveRecoveryInvalidRequest},
			wantExit:       ExitUsage,
			expectRetained: true,
			present:        []string{"Correct the request"},
			absent:         []string{"Saved partials"},
		},
		{
			name:       "discarded share stop with post-retire close failure omits saved-progress removal",
			class:      engine.FailureUsage,
			err:        engine.ReceiveFailure{Local: engine.ReceiveLocalSelectionMissing},
			cleanupErr: closeErr,
			job:        finishedJob,
			missing:    []string{"src/nope"},
			selection:  selection,
			recovery: engine.ReceiveRecoveryOutcome{
				Retention: engine.ReceiveRetentionDiscarded,
				Reason:    engine.ReceiveRecoverySelectionMissing,
				ShareStop: engine.ReceiveShareStopSender,
			}.WithInspectionRequired(),
			wantExit: ExitFailure,
			present: []string{
				"output was discarded", "Not found in this share:", `--only "src/nope"`, "share has stopped", "Inspect",
				"Cleanup also failed: An unexpected error occurred.", "The selected content was not found.",
			},
			absent: []string{"removing saved progress", "before retrying", "Saved partials"},
		},
		{
			name:       "discarded source exhausted with post-retire close failure omits saved-progress removal",
			class:      engine.FailureSourceDrift,
			err:        sourceDriftErr,
			cleanupErr: closeErr,
			job:        finishedJob,
			recovery: engine.ReceiveRecoveryOutcome{
				Retention:   engine.ReceiveRetentionDiscarded,
				Reason:      engine.ReceiveRecoveryTransferFailure,
				SourceDrift: engine.ReceiveSourceDriftExhausted,
			}.WithInspectionRequired(),
			wantExit: ExitFailure,
			present: []string{
				"output was discarded", changedSourceGuidance, "Inspect",
				"Cleanup also failed: An unexpected error occurred.", "changed during transfer",
			},
			absent: []string{"removing saved progress", "before retrying", "Saved partials"},
		},
		{
			name:       "discarded interactive discard with post-retire close failure omits saved-progress removal",
			cleanupErr: closeErr,
			job:        finishedJob,
			recovery: engine.ReceiveRecoveryOutcome{
				Retention: engine.ReceiveRetentionDiscarded,
				Reason:    engine.ReceiveRecoveryTransferFailure,
			}.WithInspectionRequired(),
			wantExit: ExitFailure,
			present:  []string{"output was discarded", "Inspect", "An unexpected error occurred."},
			absent:   []string{"removing saved progress", "before retrying", "Saved partials", "Cleanup also failed:"},
		},
		{
			name:       "partial source drift with retryable inspection keeps new-link note",
			class:      engine.FailureSourceDrift,
			err:        sourceDriftErr,
			cleanupErr: closeErr,
			job:        pausedPartialJob(512),
			recovery: engine.ReceiveRecoveryOutcome{
				Retention:   engine.ReceiveRetentionCheckpoints,
				Reason:      engine.ReceiveRecoveryTransferFailure,
				SourceDrift: engine.ReceiveSourceDriftPartial,
			}.WithInspectionRequired(),
			wantExit:       ExitFailure,
			expectRetained: true,
			present: []string{
				"Saved partials: 512 B.", partialSourceChangeNote, "Inspect", "before retrying", "removing saved progress", "unfinished output",
				"Cleanup also failed: An unexpected error occurred.", "changed during transfer",
			},
		},
		{
			name: "partial source drift with contract failure inspection keeps new-link note without retry",
			err:  engine.ErrInvalidReceiveResult,
			job:  pausedPartialJob(512),
			recovery: engine.ReceiveRecoveryOutcome{
				Retention:   engine.ReceiveRetentionCheckpoints,
				Reason:      engine.ReceiveRecoveryContractFailure,
				SourceDrift: engine.ReceiveSourceDriftPartial,
			},
			wantExit:       ExitFailure,
			expectRetained: true,
			present:        []string{partialSourceChangeNote, "Inspect", "unfinished output"},
			absent:         []string{"Saved partials", "before retrying"},
		},
		{
			name:       "partial source drift with cleanup pending keeps new-link note and unfinished cleanup wording",
			class:      engine.FailureSourceDrift,
			err:        sourceDriftErr,
			cleanupErr: closeErr,
			job:        pausedPartialJob(512),
			recovery: engine.ReceiveRecoveryOutcome{
				Retention:   engine.ReceiveRetentionCleanupPending,
				Reason:      engine.ReceiveRecoveryTransferFailure,
				SourceDrift: engine.ReceiveSourceDriftPartial,
			},
			wantExit:       ExitFailure,
			expectRetained: true,
			present: []string{
				partialSourceChangeNote, "Unfinished output cleanup did not finish", "removing saved progress", "unfinished output",
				"Cleanup also failed: An unexpected error occurred.", "changed during transfer",
			},
			absent: []string{"Saved partials", "before retrying"},
		},
		{
			name:      "partial source drift with missing selection reports both missing paths and new-link note",
			class:     engine.FailureUsage,
			err:       engine.ReceiveFailure{Local: engine.ReceiveLocalSelectionMissing},
			job:       pausedPartialJob(512),
			missing:   []string{"src/nope"},
			selection: selection,
			recovery: engine.ReceiveRecoveryOutcome{
				Retention:   engine.ReceiveRetentionCheckpoints,
				Reason:      engine.ReceiveRecoverySelectionMissing,
				SourceDrift: engine.ReceiveSourceDriftPartial,
			},
			wantExit:       ExitUsage,
			expectRetained: true,
			present:        []string{"Not found in this share:", `--only "src/nope"`, partialSourceChangeNote, "Correct --only", "unfinished output"},
			absent:         []string{"Saved partials", "before retrying"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			operation, jobID := newGetReportingIDs(t)
			if tc.unowned {
				operation = receivecontract.OperationID{}
			}
			class := tc.class
			if class == 0 {
				class = engine.FailureLocal
			}
			var cleanupClass engine.FailureClass
			if tc.cleanupErr != nil {
				cleanupClass = engine.FailureLocal
			}
			code, stderr := reportReceiveCompletion(t, engine.TaskCompletion[engine.ReceiveResult]{
				Outcome:      engine.OutcomeFailed,
				FailureClass: class,
				Err:          tc.err,
				CleanupError: tc.cleanupErr,
				CleanupClass: cleanupClass,
				Value: engine.ReceiveResult{
					Operation:             operation,
					Job:                   jobID,
					Transfer:              tc.job,
					MissingSelectionPaths: tc.missing,
					Recovery:              tc.recovery,
				},
			}, tc.selection)
			if code != tc.wantExit {
				t.Fatalf("exit=%d want=%d stderr=%q", code, tc.wantExit, stderr)
			}
			assertContainsAndExcludes(t, stderr, tc.present, tc.absent)
			assertResumeCommandContract(t, stderr, operation, tc.expectRetained)
		})
	}
}

func TestFinalizeRetirementFailureReportsFailedInsteadOfPausedOrStopped(t *testing.T) {
	outputIO, err := transferfault.NewOutput(transferfault.ScopeOutputPause, transferfault.OutputStateIO)
	if err != nil {
		t.Fatal(err)
	}
	outputBusy, err := transferfault.NewOutput(transferfault.ScopeOutputPause, transferfault.OutputFileAlreadyActive)
	if err != nil {
		t.Fatal(err)
	}
	publishedJob := func(fault transferfault.Fault) transfer.JobResult {
		return transfer.JobResult{
			Outcome:           transfer.DirectTreeOutcomePaused,
			SettlementFailure: transferfault.Wrap(fault, errors.New("retire close failed")),
			SettlementFault:   fault,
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
		}
	}

	for _, tc := range []struct {
		name           string
		fault          transferfault.Fault
		retirement     output.OperationRetirement
		sourceOmitted  uint64
		connErr        error
		wantExit       int
		wantHeadline   string
		wantInspect    bool
		expectRetained bool
		wantReason     string
		wantCleanup    string
	}{
		{
			name:         "retired trailing close error",
			fault:        outputIO,
			retirement:   output.OperationRetired,
			wantExit:     ExitOK,
			wantHeadline: "Download completed",
			wantCleanup:  "Cleanup warning: The destination could not be updated safely.",
		},
		{
			name:         "retired trailing close error with teardown share stop",
			fault:        outputIO,
			retirement:   output.OperationRetired,
			connErr:      relayset.ErrReceiverShareStopped,
			wantExit:     ExitOK,
			wantHeadline: "Download completed",
			wantCleanup:  "Cleanup warning: The destination could not be updated safely.",
		},
		{
			name:          "retired trailing close error with source omissions keeps partial completion",
			fault:         outputIO,
			retirement:    output.OperationRetired,
			sourceOmitted: 2,
			wantExit:      ExitFailure,
			wantHeadline:  "Download finished partially",
			wantReason:    "The sender could not include some source items.",
			wantCleanup:   "Cleanup also failed: The destination could not be updated safely.",
		},
		{
			name:           "cleanup pending scratch removal failure",
			fault:          outputIO,
			retirement:     output.OperationCleanupPending,
			wantExit:       ExitFailure,
			wantHeadline:   "Download failed",
			wantInspect:    true,
			expectRetained: true,
			wantReason:     "The destination could not be updated safely.",
		},
		{
			name:           "cleanup pending busy sharing violation reports busy reason",
			fault:          outputBusy,
			retirement:     output.OperationCleanupPending,
			wantExit:       ExitFailure,
			wantHeadline:   "Download failed",
			wantInspect:    true,
			expectRetained: true,
			wantReason:     "The destination is busy.",
		},
		{
			name:           "cleanup pending with source omissions preserves primary omission and secondary cleanup",
			fault:          outputIO,
			retirement:     output.OperationCleanupPending,
			sourceOmitted:  2,
			wantExit:       ExitFailure,
			wantHeadline:   "Download failed",
			wantInspect:    true,
			expectRetained: true,
			wantReason:     "The sender could not include some source items.",
			wantCleanup:    "Cleanup also failed: The destination could not be updated safely.",
		},
		{
			name:           "cleanup pending with teardown share stop suppresses share stop",
			fault:          outputIO,
			retirement:     output.OperationCleanupPending,
			connErr:        relayset.ErrReceiverShareStopped,
			wantExit:       ExitFailure,
			wantHeadline:   "Download failed",
			wantInspect:    true,
			expectRetained: true,
			wantReason:     "The destination could not be updated safely.",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			job := publishedJob(tc.fault)
			job.Progress.SourceOmittedEntries = tc.sourceOmitted
			code, stderr, operation := reportSettledReceive(
				t,
				engine.ReceiveSettlementInput{
					Result:          job,
					ConnectionError: tc.connErr,
					Retirement:      tc.retirement,
				},
				nil,
				receiveSelection{},
			)
			if code != tc.wantExit {
				t.Fatalf("exit=%d want=%d stderr=%q", code, tc.wantExit, stderr)
			}
			present := []string{tc.wantHeadline}
			absent := []string{"Download paused", "Download stopped", "share has stopped", "Unfinished output", "unfinished output", "removing saved progress"}
			if tc.wantHeadline != "Download failed" {
				absent = append(absent, "Download failed")
			}
			if tc.wantInspect {
				present = append(present, "Inspect")
			} else {
				absent = append(absent, "Inspect")
			}
			if tc.wantReason != "" {
				present = append(present, tc.wantReason)
			} else {
				absent = append(absent, "Reason:")
			}
			if tc.expectRetained {
				present = append(present, "Scratch directory cleanup did not finish", "scratch directory")
			}
			if tc.wantCleanup != "" {
				present = append(present, tc.wantCleanup)
			} else {
				absent = append(absent, "Cleanup also failed:", "Cleanup warning:")
			}
			assertContainsAndExcludes(t, stderr, present, absent)
			assertResumeCommandContract(t, stderr, operation, tc.expectRetained)
		})
	}
}

func TestReceivePrimaryFailureAndSecondaryCleanupReporting(t *testing.T) {
	terminalTransport, err := transferfault.NewSession(transferfault.ScopeSessionTerminal, transferfault.SessionTransport)
	if err != nil {
		t.Fatal(err)
	}
	outputNoSpace, err := transferfault.NewOutput(transferfault.ScopeOutputPause, transferfault.OutputNoSpace)
	if err != nil {
		t.Fatal(err)
	}
	retentionCheckpoints := engine.ReceiveRetentionCheckpoints
	retentionNone := engine.ReceiveRetentionNone
	retentionDiscarded := engine.ReceiveRetentionDiscarded
	completedJob := func(sourceOmitted uint64) transfer.JobResult {
		settlement, err := transfer.NewDirectTreeSettlement(transfer.DirectTreeSettlementSuccess)
		if err != nil {
			t.Fatal(err)
		}
		return transfer.JobResult{
			Outcome:        transfer.DirectTreeOutcomeSuccess,
			Settlement:     settlement,
			SucceededFiles: 1,
			Progress: transfer.ReceiveProgressSnapshot{
				Discovery:            transfer.DiscoveryComplete,
				CountersExact:        true,
				DiscoveredFiles:      1,
				DiscoveredBytes:      128,
				PublishedFiles:       1,
				PublishedBytes:       128,
				VerifiedBytes:        128,
				NewlyVerifiedBytes:   128,
				SourceOmittedEntries: sourceOmitted,
				FileOutcomes:         transfer.FileOutcomeSummary{DownloadedFiles: 1},
			},
		}
	}

	for _, tc := range []struct {
		name           string
		input          engine.ReceiveSettlementInput
		retention      *engine.ReceiveProgressRetention
		wantExit       int
		expectRetained bool
		present        []string
		absent         []string
	}{
		{
			name: "relay access denied without cleanup failure keeps ExitNetwork and retry guidance",
			input: engine.ReceiveSettlementInput{
				Result: transfer.JobResult{
					Outcome:          transfer.DirectTreeOutcomePaused,
					TerminationFault: terminalTransport,
					Progress: transfer.ReceiveProgressSnapshot{
						Discovery:            transfer.DiscoveryComplete,
						CountersExact:        true,
						RestartReusableBytes: 512,
					},
				},
				ReplacementError: &relayv2.RelayError{Code: v2.ErrorAccessDenied},
			},
			retention: &retentionCheckpoints,
			wantExit:  ExitNetwork,
			present: []string{
				"Saved partials: 512 B.",
				"wind resume retry",
				"Relay access was denied.",
			},
			absent: []string{"Cleanup also failed:", "Inspect"},
		},
		{
			name: "relay access denied with teardown timeout fails closed with ExitFailure and surfaces both failures",
			input: engine.ReceiveSettlementInput{
				Result: transfer.JobResult{
					Outcome:          transfer.DirectTreeOutcomePaused,
					TerminationFault: terminalTransport,
					Progress: transfer.ReceiveProgressSnapshot{
						Discovery:            transfer.DiscoveryComplete,
						CountersExact:        true,
						RestartReusableBytes: 512,
					},
				},
				ReplacementError:   &relayv2.RelayError{Code: v2.ErrorAccessDenied},
				OutputCleanupError: context.DeadlineExceeded,
			},
			retention:      &retentionCheckpoints,
			wantExit:       ExitFailure,
			expectRetained: true,
			present: []string{
				"Saved partials: 512 B.",
				"Inspect",
				"Cleanup also failed: The operation timed out.",
				"Relay access was denied.",
			},
			absent: []string{"wind resume retry"},
		},
		{
			name: "disk full with teardown timeout keeps output no space and surfaces cleanup timeout",
			input: engine.ReceiveSettlementInput{
				Result: transfer.JobResult{
					Outcome:          transfer.DirectTreeOutcomePaused,
					TerminationFault: outputNoSpace,
					Progress: transfer.ReceiveProgressSnapshot{
						Discovery:            transfer.DiscoveryComplete,
						CountersExact:        true,
						RestartReusableBytes: 512,
					},
				},
				OutputCleanupError: context.DeadlineExceeded,
			},
			retention:      &retentionCheckpoints,
			wantExit:       ExitFailure,
			expectRetained: true,
			present: []string{
				"Saved partials: 512 B.",
				"Inspect",
				"Cleanup also failed: The operation timed out.",
				"no space left on the device",
			},
			absent: []string{"wind resume retry"},
		},
		{
			name: "same-type primary deadline and cleanup timeout still surface secondary cleanup failure",
			input: engine.ReceiveSettlementInput{
				Result: transfer.JobResult{
					Outcome:                 transfer.DirectTreeOutcomePaused,
					TerminationInterruption: transfer.TransferInterruptionDeadline,
					TerminationCause:        context.DeadlineExceeded,
					Progress: transfer.ReceiveProgressSnapshot{
						Discovery:            transfer.DiscoveryComplete,
						CountersExact:        true,
						RestartReusableBytes: 512,
					},
				},
				OutputCleanupError: context.DeadlineExceeded,
			},
			retention:      &retentionCheckpoints,
			wantExit:       ExitFailure,
			expectRetained: true,
			present: []string{
				"Saved partials: 512 B.",
				"Inspect",
				"Cleanup also failed: The operation timed out.",
				"Reason: The operation timed out.",
			},
			absent: []string{"wind resume retry"},
		},
		{
			name: "pure source drift with teardown timeout fails closed while keeping source drift guidance",
			input: engine.ReceiveSettlementInput{
				Result:             sourceDriftJob(t),
				OutputCleanupError: context.DeadlineExceeded,
			},
			retention: &retentionDiscarded,
			wantExit:  ExitFailure,
			present: []string{
				changedSourceGuidance,
				"Inspect",
				"Cleanup also failed: The operation timed out.",
				"Download stopped",
				"because the source changed",
				"changed during transfer",
			},
			absent: []string{"wind resume retry", "Saved partials"},
		},
		{
			name: "source omissions with teardown timeout fails closed and surfaces both failures",
			input: engine.ReceiveSettlementInput{
				Result:             completedJob(2),
				OutputCleanupError: context.DeadlineExceeded,
			},
			retention: &retentionNone,
			wantExit:  ExitFailure,
			present: []string{
				"Inspect",
				"Cleanup also failed: The operation timed out.",
				"source items not included",
				"not included",
			},
			absent: []string{"Saved partials", "before retrying"},
		},
		{
			name: "voluntary caller cancellation revoked by cleanup timeout reports timeout once without secondary line",
			input: engine.ReceiveSettlementInput{
				Result: transfer.JobResult{
					Outcome:                 transfer.DirectTreeOutcomePaused,
					TerminationInterruption: transfer.TransferInterruptionCanceled,
					TerminationCause:        context.Canceled,
					Progress: transfer.ReceiveProgressSnapshot{
						Discovery:            transfer.DiscoveryComplete,
						CountersExact:        true,
						RestartReusableBytes: 512,
					},
				},
				ContextError:       context.Canceled,
				OutputCleanupError: context.DeadlineExceeded,
			},
			retention:      &retentionCheckpoints,
			wantExit:       ExitFailure,
			expectRetained: true,
			present:        []string{"Saved partials: 512 B.", "Inspect", "Reason: The operation timed out."},
			absent:         []string{"Cleanup also failed:", "wind resume retry"},
		},
		{
			name: "nominal success revoked by cleanup timeout reports timeout once without duplicate secondary line",
			input: engine.ReceiveSettlementInput{
				Result:             completedJob(0),
				OutputCleanupError: context.DeadlineExceeded,
			},
			retention: &retentionNone,
			wantExit:  ExitFailure,
			present:   []string{"Inspect", "Reason: The operation timed out."},
			absent:    []string{"Cleanup also failed:", "Saved partials", "before retrying"},
		},
		{
			name: "nominal success with runtime cleanup failure keeps ExitOK and cleanup warning",
			input: engine.ReceiveSettlementInput{
				Result:              completedJob(0),
				Retirement:          output.OperationRetired,
				RuntimeCleanupError: errors.New("udp socket close failed"),
			},
			retention: &retentionNone,
			wantExit:  ExitOK,
			present:   []string{"Download completed", "Cleanup warning: An unexpected error occurred."},
			absent:    []string{"Download failed", "Reason:", "Inspect", "Cleanup also failed:", "Saved partials", "before retrying"},
		},
		{
			name: "relay access denied with runtime teardown failure keeps paused headline retry guidance and ExitNetwork",
			input: engine.ReceiveSettlementInput{
				Result: transfer.JobResult{
					Outcome:          transfer.DirectTreeOutcomePaused,
					TerminationFault: terminalTransport,
					Progress: transfer.ReceiveProgressSnapshot{
						Discovery:            transfer.DiscoveryComplete,
						CountersExact:        true,
						RestartReusableBytes: 512,
					},
				},
				ReplacementError:    &relayv2.RelayError{Code: v2.ErrorAccessDenied},
				RuntimeCleanupError: errors.New("udp socket close failed"),
			},
			retention: &retentionCheckpoints,
			wantExit:  ExitNetwork,
			present: []string{
				"Download paused",
				"Saved partials: 512 B.",
				"wind resume retry",
				"Cleanup also failed: An unexpected error occurred.",
				"Relay access was denied.",
			},
			absent: []string{"Inspect", "Download failed"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, stderr, operation := reportSettledReceive(t, tc.input, tc.retention, receiveSelection{})
			if code != tc.wantExit {
				t.Fatalf("exit=%d want=%d stderr=%q", code, tc.wantExit, stderr)
			}
			assertContainsAndExcludes(t, stderr, tc.present, tc.absent)
			if cleanupIdx := strings.Index(stderr, "Cleanup also failed:"); cleanupIdx >= 0 {
				reasonIdx := strings.Index(stderr, "Reason:")
				if reasonIdx < 0 || reasonIdx >= cleanupIdx {
					t.Fatalf("secondary cleanup must follow primary Reason: %q", stderr)
				}
			}
			if tc.wantExit == ExitFailure {
				assertResumeCommandContract(t, stderr, operation, tc.expectRetained)
			}
		})
	}
}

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
			cleanupIdx := strings.Index(output, "Cleanup also failed:")
			if primaryIdx < 0 || cleanupIdx < 0 || primaryIdx >= cleanupIdx {
				t.Fatalf("secondary cleanup must follow %q: %q", tc.wantPrimaryLead, output)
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
