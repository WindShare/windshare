package cli

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/core/transfer"
	transferfault "github.com/windshare/windshare/core/transfer/fault"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/output"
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
		settled.Value.Recovery = settled.Value.Recovery.WithRetention(*overrideRetention)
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
			input:          engine.ReceiveSettlementInput{Result: finishedJob, CleanupError: errors.New("teardown cleanup failed")},
			retention:      &retentionCheckpoints,
			wantExit:       ExitUsage,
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
			present:        []string{"Not found in this share:", `--only "src/nope"`, "Scratch directory cleanup did not finish", "Inspect", "scratch directory"},
			absent:         []string{"Saved partials", "before retrying", "Unfinished output", "unfinished output", "removing saved progress"},
		},
		{
			name:      "post-retire close failure on path selection omits discard and retry claims",
			retention: engine.ReceiveRetentionNone,
			inspect:   true,
			missing:   []string{"src/nope"},
			present:   []string{"Not found in this share:", `--only "src/nope"`, "Inspect"},
			absent:    []string{"output was discarded", "Saved partials", "before retrying", "removing saved progress"},
		},
		{
			name:      "post-retire close failure on opaque node-ID selection omits missing paths and retry claims",
			retention: engine.ReceiveRetentionNone,
			inspect:   true,
			missing:   nil,
			present:   []string{"Inspect"},
			absent:    []string{"Not found in this share:", "output was discarded", "Saved partials", "before retrying", "removing saved progress"},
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
				FailureClass: engine.FailureLocal,
				Err:          closeErr,
				CleanupError: closeErr,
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
			err:            closeErr,
			cleanupErr:     closeErr,
			job:            pausedPartialJob(512),
			recovery:       engine.ReceiveRecoveryOutcome{Retention: engine.ReceiveRetentionCheckpoints, Reason: engine.ReceiveRecoveryTransferFailure}.WithInspectionRequired(),
			wantExit:       ExitFailure,
			expectRetained: true,
			present:        []string{"Saved partials: 512 B.", "Inspect", "before retrying", "removing saved progress"},
		},
		{
			name:       "retryable inspection without owned operation keeps retry-only lead-in",
			err:        closeErr,
			cleanupErr: closeErr,
			unowned:    true,
			recovery:   engine.ReceiveRecoveryOutcome{Retention: engine.ReceiveRetentionCheckpoints, Reason: engine.ReceiveRecoveryTransferFailure}.WithInspectionRequired(),
			wantExit:   ExitFailure,
			present:    []string{"Inspect", "before retrying"},
			absent:     []string{"removing saved progress"},
		},
		{
			name:           "non-retryable contract failure with retained checkpoints avoids saved partials and retry",
			err:            engine.ErrInvalidReceiveResult,
			job:            pausedPartialJob(512),
			recovery:       engine.ReceiveRecoveryOutcome{Retention: engine.ReceiveRetentionCheckpoints, Reason: engine.ReceiveRecoveryContractFailure},
			wantExit:       ExitFailure,
			expectRetained: true,
			present:        []string{"Inspect"},
			absent:         []string{"Saved partials", "before retrying"},
		},
		{
			name:       "non-retryable terminal close failure without retained output avoids retry and discard claims",
			err:        closeErr,
			cleanupErr: closeErr,
			job:        finishedJob,
			recovery:   engine.ReceiveRecoveryOutcome{Retention: engine.ReceiveRetentionNone, Reason: engine.ReceiveRecoveryTransferCompleted}.WithInspectionRequired(),
			wantExit:   ExitFailure,
			present:    []string{"Inspect"},
			absent:     []string{"before retrying", "removing saved progress", "output was discarded", "Saved partials"},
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
			err:        closeErr,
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
			present:  []string{"output was discarded", "Not found in this share:", `--only "src/nope"`, "share has stopped", "Inspect"},
			absent:   []string{"removing saved progress", "before retrying", "Saved partials"},
		},
		{
			name:       "discarded source exhausted with post-retire close failure omits saved-progress removal",
			err:        closeErr,
			cleanupErr: closeErr,
			job:        finishedJob,
			recovery: engine.ReceiveRecoveryOutcome{
				Retention:   engine.ReceiveRetentionDiscarded,
				Reason:      engine.ReceiveRecoveryTransferFailure,
				SourceDrift: engine.ReceiveSourceDriftExhausted,
			}.WithInspectionRequired(),
			wantExit: ExitFailure,
			present:  []string{"output was discarded", changedSourceGuidance, "Inspect"},
			absent:   []string{"removing saved progress", "before retrying", "Saved partials"},
		},
		{
			name:       "discarded interactive discard with post-retire close failure omits saved-progress removal",
			err:        closeErr,
			cleanupErr: closeErr,
			job:        finishedJob,
			recovery: engine.ReceiveRecoveryOutcome{
				Retention: engine.ReceiveRetentionDiscarded,
				Reason:    engine.ReceiveRecoveryTransferFailure,
			}.WithInspectionRequired(),
			wantExit: ExitFailure,
			present:  []string{"output was discarded", "Inspect"},
			absent:   []string{"removing saved progress", "before retrying", "Saved partials"},
		},
		{
			name:       "partial source drift with retryable inspection keeps new-link note",
			err:        closeErr,
			cleanupErr: closeErr,
			job:        pausedPartialJob(512),
			recovery: engine.ReceiveRecoveryOutcome{
				Retention:   engine.ReceiveRetentionCheckpoints,
				Reason:      engine.ReceiveRecoveryTransferFailure,
				SourceDrift: engine.ReceiveSourceDriftPartial,
			}.WithInspectionRequired(),
			wantExit:       ExitFailure,
			expectRetained: true,
			present:        []string{"Saved partials: 512 B.", partialSourceChangeNote, "Inspect", "before retrying", "removing saved progress", "unfinished output"},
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
			err:        closeErr,
			cleanupErr: closeErr,
			job:        pausedPartialJob(512),
			recovery: engine.ReceiveRecoveryOutcome{
				Retention:   engine.ReceiveRetentionCleanupPending,
				Reason:      engine.ReceiveRecoveryTransferFailure,
				SourceDrift: engine.ReceiveSourceDriftPartial,
			},
			wantExit:       ExitFailure,
			expectRetained: true,
			present:        []string{partialSourceChangeNote, "Unfinished output cleanup did not finish", "removing saved progress", "unfinished output"},
			absent:         []string{"Saved partials", "before retrying"},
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
			code, stderr := reportReceiveCompletion(t, engine.TaskCompletion[engine.ReceiveResult]{
				Outcome:      engine.OutcomeFailed,
				FailureClass: class,
				Err:          tc.err,
				CleanupError: tc.cleanupErr,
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
	publishedJob := transfer.JobResult{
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
	}

	for _, tc := range []struct {
		name           string
		retirement     output.OperationRetirement
		sourceOmitted  uint64
		connErr        error
		expectRetained bool
	}{
		{name: "retired trailing close error", retirement: output.OperationRetired},
		{name: "retired trailing close error with teardown share stop", retirement: output.OperationRetired, connErr: relayset.ErrReceiverShareStopped},
		{name: "cleanup pending scratch removal failure", retirement: output.OperationCleanupPending, expectRetained: true},
		{name: "cleanup pending with source omissions uses scratch wording", retirement: output.OperationCleanupPending, sourceOmitted: 2, expectRetained: true},
		{name: "cleanup pending with teardown share stop suppresses share stop", retirement: output.OperationCleanupPending, connErr: relayset.ErrReceiverShareStopped, expectRetained: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			job := publishedJob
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
			if code != ExitFailure {
				t.Fatalf("exit=%d want=%d stderr=%q", code, ExitFailure, stderr)
			}
			present := []string{"Inspect", "Download failed"}
			absent := []string{"Download paused", "Download stopped", "share has stopped", "Unfinished output", "unfinished output", "removing saved progress"}
			if tc.expectRetained {
				present = append(present, "Scratch directory cleanup did not finish", "scratch directory")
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
			name: "relay access denied with teardown timeout keeps network exit and surfaces both failures",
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
				CleanupError:     context.DeadlineExceeded,
			},
			retention:      &retentionCheckpoints,
			wantExit:       ExitNetwork,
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
				CleanupError: context.DeadlineExceeded,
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
			name: "nominal success revoked by cleanup timeout reports timeout once without duplicate secondary line",
			input: engine.ReceiveSettlementInput{
				Result: transfer.JobResult{
					Outcome: transfer.DirectTreeOutcomeSuccess,
					Settlement: func() transfer.DirectTreeSettlement {
						s, err := transfer.NewDirectTreeSettlement(transfer.DirectTreeSettlementSuccess)
						if err != nil {
							t.Fatal(err)
						}
						return s
					}(),
					SucceededFiles: 1,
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
				},
				CleanupError: context.DeadlineExceeded,
			},
			retention: &retentionNone,
			wantExit:  ExitFailure,
			present:   []string{"Inspect", "The operation timed out."},
			absent:    []string{"Cleanup also failed:", "Saved partials", "before retrying"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, stderr, operation := reportSettledReceive(t, tc.input, tc.retention, receiveSelection{})
			if code != tc.wantExit {
				t.Fatalf("exit=%d want=%d stderr=%q", code, tc.wantExit, stderr)
			}
			assertContainsAndExcludes(t, stderr, tc.present, tc.absent)
			assertResumeCommandContract(t, stderr, operation, tc.expectRetained)
		})
	}
}
