package receive

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/link"
	"github.com/windshare/windshare/core/transfer"
	transferfault "github.com/windshare/windshare/core/transfer/fault"
	"github.com/windshare/windshare/engine/internal/task"
	"github.com/windshare/windshare/engine/output"
)

// publishedMissingSelectionResult is a settled partial tree whose only gap is a
// proven missing selection target: every matched file is already published.
func publishedMissingSelectionResult(t *testing.T) transfer.JobResult {
	t.Helper()
	settlement, err := transfer.NewDirectTreeSettlement(transfer.DirectTreeSettlementPartial)
	if err != nil {
		t.Fatal(err)
	}
	return transfer.JobResult{
		Outcome:                    transfer.DirectTreeOutcomePartial,
		Settlement:                 settlement,
		SelectionFailureReason:     transfer.SelectionFailureTargetMissing,
		SelectionResolutionFailure: transfer.ErrSelectionTargetMissing,
		MissingSelections:          []transfer.MissingSelection{{Path: "src/nope"}},
		SucceededFiles:             1,
		Progress: transfer.ReceiveProgressSnapshot{
			Discovery:          transfer.DiscoveryComplete,
			CountersExact:      true,
			DiscoveredFiles:    1,
			DiscoveredBytes:    2,
			PublishedFiles:     1,
			PublishedBytes:     2,
			VerifiedBytes:      2,
			NewlyVerifiedBytes: 2,
			FileOutcomes:       transfer.FileOutcomeSummary{DownloadedFiles: 1},
		},
	}
}

func runSettledSelectionAttempt(
	t *testing.T,
	input SettlementInput,
	configureAuthority func(*retainedAttemptAuthority),
	interactive bool,
) (task.Completion[Result], *retainedAttemptAuthority, []diagnostics.Record) {
	t.Helper()
	prepared, authority := recoveryTestPreparation(t)
	if configureAuthority != nil {
		configureAuthority(authority)
	}
	stream, err := diagnostics.NewStream(16, nil)
	if err != nil {
		t.Fatal(err)
	}
	request := Request{
		Capability:   link.Link{Suite: link.SuiteSenderAuthenticated},
		Connectivity: ConnectivityRelayOnly,
		Diagnostics:  stream.Sink(),
	}
	prompts := 0
	if interactive {
		request.OnPause = func(context.Context, Pause) (RecoveryAction, error) {
			prompts++
			return RecoveryExit, nil
		}
	}
	attempts := 0
	completed := runOperation(t.Context(), request, Dependencies{}, func(_ context.Context, _ preparedRequest, _ Dependencies, retained *getOutputPreparation) attemptOutcome {
		attempts++
		*retained = prepared
		return transferAttemptOutcome(input)
	})
	stream.Close()
	var records []diagnostics.Record
	for rec := range stream.Records() {
		records = append(records, rec)
	}
	if attempts != 1 || prompts != 0 || authority.closes != 1 {
		t.Fatalf("attempts=%d prompts=%d closes=%d", attempts, prompts, authority.closes)
	}
	return completed, authority, records
}

func findDiagnosticRecord(records []diagnostics.Record, name string) (diagnostics.Record, bool) {
	for _, rec := range records {
		if rec.Name() == name {
			return rec, true
		}
	}
	return diagnostics.Record{}, false
}

func TestFullyPublishedMissingSelectionRetiresItsOperation(t *testing.T) {
	for _, interactive := range []bool{false, true} {
		t.Run(fmt.Sprintf("interactive=%t", interactive), func(t *testing.T) {
			completed, authority, records := runSettledSelectionAttempt(
				t,
				SettlementInput{Result: publishedMissingSelectionResult(t)},
				nil,
				interactive,
			)
			// A finished selection must retire without discarding output, so its
			// delivered empty directories survive the missing target.
			if authority.discards != 0 || authority.retires != 1 || completed.Outcome != task.OutcomePartial || completed.FailureClass != task.FailureUsage ||
				completed.Value.Recovery != (RecoveryOutcome{Retention: RetentionNone, Reason: RecoverySelectionMissing}) ||
				!slices.Equal(completed.Value.MissingSelections, []transfer.MissingSelection{{Path: "src/nope"}}) {
				t.Fatalf("discards=%d retires=%d completion=%+v", authority.discards, authority.retires, completed)
			}
			retired, ok := findDiagnosticRecord(records, "receive.uncontinuable_output_retired")
			if !ok || retired.Payload().Get("reason").Text() != "selection_missing" ||
				retired.Payload().Get("retention").Text() != "none" ||
				retired.Payload().Get("cleanup_pending").Bool() || retired.Payload().Get("failed").Bool() {
				t.Fatalf("retired diagnostic = (%+v, %t)", retired, ok)
			}
		})
	}
}

func TestFullyPublishedMissingSelectionWithTeardownShareStopPreservesMissingPaths(t *testing.T) {
	completed, authority, _ := runSettledSelectionAttempt(
		t,
		SettlementInput{
			Result:          publishedMissingSelectionResult(t),
			ConnectionError: relayset.ErrReceiverShareStopped,
		},
		nil,
		false,
	)
	if authority.discards != 0 || authority.retires != 1 || completed.Outcome != task.OutcomePartial || completed.FailureClass != task.FailureUsage ||
		completed.Value.Recovery != (RecoveryOutcome{Retention: RetentionNone, Reason: RecoverySelectionMissing}) ||
		!slices.Equal(completed.Value.MissingSelections, []transfer.MissingSelection{{Path: "src/nope"}}) {
		t.Fatalf("discards=%d retires=%d completion=%+v", authority.discards, authority.retires, completed)
	}

	cleanupErr := errors.New("teardown cleanup failed")
	withCleanup, cleanupAuthority, _ := runSettledSelectionAttempt(
		t,
		SettlementInput{
			Result:             publishedMissingSelectionResult(t),
			ConnectionError:    relayset.ErrReceiverShareStopped,
			OutputCleanupError: cleanupErr,
		},
		nil,
		false,
	)
	failure, ok := errors.AsType[Failure](withCleanup.Err)
	if cleanupAuthority.discards != 0 || cleanupAuthority.retires != 0 || withCleanup.Outcome != task.OutcomeFailed || withCleanup.FailureClass != task.FailureUsage ||
		!ok || failure.Local != LocalSelectionMissing ||
		errors.Is(withCleanup.Err, cleanupErr) || !errors.Is(withCleanup.CleanupError, cleanupErr) ||
		withCleanup.CleanupClass != task.FailureLocal || !withCleanup.Settlement.Valid() ||
		withCleanup.Value.Recovery != (RecoveryOutcome{Retention: RetentionCheckpoints, Reason: RecoverySelectionMissing}.WithInspectionRequired()) ||
		withCleanup.Value.Recovery.RetryableAfterInspection() ||
		!slices.Equal(withCleanup.Value.MissingSelections, []transfer.MissingSelection{{Path: "src/nope"}}) {
		t.Fatalf("discards=%d completion=%+v failure=%+v", cleanupAuthority.discards, withCleanup, failure)
	}
}

func TestInterruptedMissingSelectionRetiresAfterRetryCompletesMatchedWork(t *testing.T) {
	prepared, authority := recoveryTestPreparation(t)
	transport, err := transferfault.NewSession(transferfault.ScopeSessionTerminal, transferfault.SessionTransport)
	if err != nil {
		t.Fatal(err)
	}
	partial, err := transfer.NewDirectTreeSettlement(transfer.DirectTreeSettlementPartial)
	if err != nil {
		t.Fatal(err)
	}
	attempts, prompts := 0, 0
	request := Request{
		Capability:   link.Link{Suite: link.SuiteSenderAuthenticated},
		Connectivity: ConnectivityRelayOnly,
		OnPause: func(_ context.Context, pause Pause) (RecoveryAction, error) {
			prompts++
			if prompts > 1 || !pause.Allows(RecoveryRetry) || pause.Recovery.Retention != RetentionCheckpoints {
				t.Fatalf("unexpected pause %d: %+v", prompts, pause)
			}
			return RecoveryRetry, nil
		},
	}
	completed := runOperation(t.Context(), request, Dependencies{}, func(_ context.Context, _ preparedRequest, _ Dependencies, retained *getOutputPreparation) attemptOutcome {
		attempts++
		if attempts == 1 {
			*retained = prepared
			return transferAttemptOutcome(SettlementInput{
				Result: transfer.JobResult{
					Outcome:                    transfer.DirectTreeOutcomePaused,
					TerminationFault:           transport,
					SelectionFailureReason:     transfer.SelectionFailureTargetMissing,
					SelectionResolutionFailure: transfer.ErrSelectionTargetMissing,
					MissingSelections:          []transfer.MissingSelection{{Path: "src/nope"}},
					SucceededFiles:             1,
					Progress: transfer.ReceiveProgressSnapshot{
						Discovery:            transfer.DiscoveryComplete,
						CountersExact:        true,
						DiscoveredFiles:      2,
						DiscoveredBytes:      10,
						PublishedFiles:       1,
						PublishedBytes:       4,
						VerifiedBytes:        7,
						NewlyVerifiedBytes:   7,
						RestartReusableBytes: 3,
						FileOutcomes:         transfer.FileOutcomeSummary{DownloadedFiles: 1, PausedFiles: 1},
					},
				},
			})
		}
		return transferAttemptOutcome(SettlementInput{
			Result: transfer.JobResult{
				Outcome:                    transfer.DirectTreeOutcomePartial,
				Settlement:                 partial,
				SelectionFailureReason:     transfer.SelectionFailureTargetMissing,
				SelectionResolutionFailure: transfer.ErrSelectionTargetMissing,
				MissingSelections:          []transfer.MissingSelection{{Path: "src/nope"}},
				SucceededFiles:             2,
				Progress: transfer.ReceiveProgressSnapshot{
					Discovery:                transfer.DiscoveryComplete,
					CountersExact:            true,
					DiscoveredFiles:          2,
					DiscoveredBytes:          10,
					PublishedFiles:           2,
					PublishedBytes:           10,
					PreviouslyPublishedBytes: 4,
					VerifiedBytes:            6,
					NewlyVerifiedBytes:       3,
					FileOutcomes:             transfer.FileOutcomeSummary{PreviouslyPublishedFiles: 1, ResumedFiles: 1},
				},
			},
		})
	})
	if attempts != 2 || prompts != 1 || authority.discards != 0 || authority.retires != 1 || authority.closes != 1 ||
		completed.Outcome != task.OutcomePartial || completed.FailureClass != task.FailureUsage ||
		completed.Value.Recovery != (RecoveryOutcome{Retention: RetentionNone, Reason: RecoverySelectionMissing}) ||
		!slices.Equal(completed.Value.MissingSelections, []transfer.MissingSelection{{Path: "src/nope"}}) {
		t.Fatalf("attempts=%d prompts=%d discards=%d retires=%d closes=%d completion=%+v",
			attempts, prompts, authority.discards, authority.retires, authority.closes, completed)
	}
}

func TestMissingSelectionKeepsOperationWhileOtherWorkRemains(t *testing.T) {
	drift, err := transferfault.NewSource(transferfault.ScopeFileLocal, transferfault.SourceRevisionChanged)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name               string
		mutate             func(*transfer.JobResult)
		configureAuthority func(*retainedAttemptAuthority)
		wantInspection     bool
	}{
		{"reusable partial ranges", func(r *transfer.JobResult) { r.Progress.RestartReusableBytes = 1 }, nil, false},
		{"unpublished matched file", func(r *transfer.JobResult) {
			r.Progress.DiscoveredFiles, r.Progress.DiscoveredBytes = 2, 4
			r.Progress.FileOutcomes.PausedFiles = 1
		}, nil, false},
		{"file outcomes published mismatch", func(r *transfer.JobResult) {
			r.Progress.FileOutcomes.DownloadedFiles = 0
		}, nil, false},
		{"source drift", func(r *transfer.JobResult) { r.SourceDriftFault = drift }, nil, false},
		{"incomplete discovery", func(r *transfer.JobResult) { r.Progress.Discovery = transfer.DiscoveryFailed }, nil, false},
		{"failed settlement", func(r *transfer.JobResult) {
			r.Settlement, _ = transfer.NewDirectTreeSettlement(transfer.DirectTreeSettlementFailed)
		}, nil, false},
		{"spoofed selection error without authoritative reason", func(r *transfer.JobResult) {
			r.SelectionFailureReason = 0
			r.SelectionResolutionFailure = spoofedMissingSelectionError{}
		}, nil, false},
		{"busy non-idle operation", nil, func(a *retainedAttemptAuthority) { a.busy = true }, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			result := publishedMissingSelectionResult(t)
			if test.mutate != nil {
				test.mutate(&result)
			}
			completed, authority, _ := runSettledSelectionAttempt(
				t, SettlementInput{Result: result}, test.configureAuthority, false,
			)
			if authority.discards != 0 || authority.retires != 0 || completed.Value.Recovery.Retention != RetentionCheckpoints ||
				completed.Value.Recovery.NeedsInspection() != test.wantInspection {
				t.Fatalf("discards=%d retires=%d recovery=%+v wantInspection=%t", authority.discards, authority.retires, completed.Value.Recovery, test.wantInspection)
			}
		})
	}
}

func TestMissingSelectionRetireFailureProjectsCleanupPendingAndPreservesMissingPaths(t *testing.T) {
	discardErr := errors.New("scratch removal failed")
	completed, authority, records := runSettledSelectionAttempt(
		t,
		SettlementInput{Result: publishedMissingSelectionResult(t)},
		func(a *retainedAttemptAuthority) { a.discardErr = discardErr },
		false,
	)
	rec := completed.Value.Recovery
	failure, hasFailure := errors.AsType[Failure](completed.Err)
	if authority.discards != 0 || authority.retires != 1 || completed.Outcome != task.OutcomeFailed || completed.FailureClass != task.FailureUsage ||
		!hasFailure || failure.Local != LocalSelectionMissing ||
		rec.Retention != RetentionCleanupPending || !rec.CleanupPending() ||
		rec.Reason != RecoverySelectionMissing || !rec.NeedsInspection() ||
		rec.RetryableAfterInspection() ||
		!slices.Equal(completed.Value.MissingSelections, []transfer.MissingSelection{{Path: "src/nope"}}) ||
		errors.Is(completed.Err, discardErr) || !errors.Is(completed.CleanupError, discardErr) ||
		completed.CleanupClass != task.FailureLocal || !completed.Settlement.Valid() {
		t.Fatalf("discards=%d retires=%d completion=%+v failure=%+v", authority.discards, authority.retires, completed, failure)
	}
	retired, ok := findDiagnosticRecord(records, "receive.uncontinuable_output_retired")
	if !ok || retired.Payload().Get("reason").Text() != "selection_missing" ||
		retired.Payload().Get("retention").Text() != "cleanup_pending" ||
		retired.Payload().Get("cleanup_result").Text() != "pending" ||
		retired.Payload().Get("cleanup_scope").Text() != "output" ||
		!retired.Payload().Get("inspection_required").Bool() ||
		!retired.Payload().Get("cleanup_pending").Bool() || !retired.Payload().Get("failed").Bool() {
		t.Fatalf("retired diagnostic = (%+v, %t)", retired, ok)
	}

	t.Run("retired with trailing close failure projects none with runtime cleanup", func(t *testing.T) {
		closeErr := errors.New("dir lock close failed")
		state := output.OperationRetired
		completed, authority, records := runSettledSelectionAttempt(
			t,
			SettlementInput{Result: publishedMissingSelectionResult(t)},
			func(a *retainedAttemptAuthority) {
				a.discardErr = closeErr
				a.discardRetirement = &state
			},
			false,
		)
		rec := completed.Value.Recovery
		failure, hasFailure := errors.AsType[Failure](completed.Err)
		if authority.discards != 0 || authority.retires != 1 || completed.Outcome != task.OutcomePartial || completed.FailureClass != task.FailureUsage ||
			!hasFailure || failure.Local != LocalSelectionMissing ||
			completed.Value.CleanupScope != CleanupScopeRuntime ||
			rec != (RecoveryOutcome{Retention: RetentionNone, Reason: RecoverySelectionMissing}) ||
			rec.NeedsInspection() || rec.CleanupPending() || rec.RetryableAfterInspection() ||
			!slices.Equal(completed.Value.MissingSelections, []transfer.MissingSelection{{Path: "src/nope"}}) ||
			errors.Is(completed.Err, closeErr) || !errors.Is(completed.CleanupError, closeErr) ||
			completed.CleanupClass != task.FailureLocal || completed.LocalCleanupError() == nil ||
			!completed.Settlement.Valid() {
			t.Fatalf("discards=%d retires=%d completion=%+v failure=%+v", authority.discards, authority.retires, completed, failure)
		}
		diag, ok := findDiagnosticRecord(records, "receive.uncontinuable_output_retired")
		if !ok || diag.Payload().Get("retention").Text() != "none" ||
			diag.Payload().Get("cleanup_result").Text() != "removed" ||
			diag.Payload().Get("cleanup_scope").Text() != "runtime" ||
			diag.Payload().Get("inspection_required").Bool() ||
			diag.Payload().Get("cleanup_pending").Bool() || !diag.Payload().Get("failed").Bool() {
			t.Fatalf("retired diagnostic = (%+v, %t)", diag, ok)
		}
	})

	t.Run("pre-mutation cancel keeps retained checkpoints", func(t *testing.T) {
		state := output.OperationRetained
		completed, authority, records := runSettledSelectionAttempt(
			t,
			SettlementInput{Result: publishedMissingSelectionResult(t)},
			func(a *retainedAttemptAuthority) {
				a.discardErr = context.DeadlineExceeded
				a.discardRetirement = &state
			},
			false,
		)
		rec := completed.Value.Recovery
		failure, hasFailure := errors.AsType[Failure](completed.Err)
		if authority.discards != 0 || authority.retires != 1 || completed.Outcome != task.OutcomeFailed || completed.FailureClass != task.FailureUsage ||
			!hasFailure || failure.Local != LocalSelectionMissing ||
			completed.Value.CleanupScope != CleanupScopeOutput ||
			rec != (RecoveryOutcome{Retention: RetentionCheckpoints, Reason: RecoverySelectionMissing}.WithInspectionRequired()) ||
			rec.CleanupPending() || rec.RetryableAfterInspection() ||
			!slices.Equal(completed.Value.MissingSelections, []transfer.MissingSelection{{Path: "src/nope"}}) ||
			errors.Is(completed.Err, context.DeadlineExceeded) || !errors.Is(completed.CleanupError, context.DeadlineExceeded) ||
			completed.CleanupClass != task.FailureLocal || !completed.Settlement.Valid() {
			t.Fatalf("discards=%d retires=%d completion=%+v failure=%+v", authority.discards, authority.retires, completed, failure)
		}
		diag, ok := findDiagnosticRecord(records, "receive.uncontinuable_output_retired")
		if !ok || diag.Payload().Get("retention").Text() != "checkpoints" ||
			diag.Payload().Get("cleanup_result").Text() != "failed" ||
			diag.Payload().Get("cleanup_scope").Text() != "output" ||
			!diag.Payload().Get("inspection_required").Bool() ||
			diag.Payload().Get("cleanup_pending").Bool() || !diag.Payload().Get("failed").Bool() {
			t.Fatalf("retired diagnostic = (%+v, %t)", diag, ok)
		}
	})

	t.Run("source exhausted retired with trailing close failure projects discarded with runtime cleanup", func(t *testing.T) {
		closeErr := errors.New("ctrl dir close failed")
		state := output.OperationRetired
		completed, authority, records := runSettledSelectionAttempt(
			t,
			pureSourceDrift(t),
			func(a *retainedAttemptAuthority) {
				a.discardErr = closeErr
				a.discardRetirement = &state
			},
			false,
		)
		rec := completed.Value.Recovery
		failure, hasFailure := errors.AsType[Failure](completed.Err)
		if authority.discards != 1 || authority.retires != 0 || completed.Outcome != task.OutcomePartial || completed.FailureClass != task.FailureSourceDrift ||
			!hasFailure || !failure.Fault.SourceChanged() ||
			completed.Value.CleanupScope != CleanupScopeRuntime ||
			rec.Retention != RetentionDiscarded || rec.CleanupPending() || rec.NeedsInspection() ||
			!rec.SourceExhausted() || rec.RetryableAfterInspection() ||
			errors.Is(completed.Err, closeErr) || !errors.Is(completed.CleanupError, closeErr) ||
			completed.CleanupClass != task.FailureLocal || completed.LocalCleanupError() == nil ||
			!completed.Settlement.Valid() {
			t.Fatalf("discards=%d retires=%d completion=%+v failure=%+v", authority.discards, authority.retires, completed, failure)
		}
		diag, ok := findDiagnosticRecord(records, "receive.uncontinuable_output_retired")
		if !ok || diag.Payload().Get("reason").Text() != "transfer_failure" ||
			diag.Payload().Get("retention").Text() != "discarded" ||
			diag.Payload().Get("cleanup_scope").Text() != "runtime" ||
			diag.Payload().Get("inspection_required").Bool() ||
			diag.Payload().Get("cleanup_pending").Bool() || !diag.Payload().Get("failed").Bool() {
			t.Fatalf("retired diagnostic = (%+v, %t)", diag, ok)
		}
	})
}

func TestFinishedMissingSelectionAuthorityCloseFailureKeepsRetentionNoneAndMissingPaths(t *testing.T) {
	closeErr := errors.New("authority close failed")
	for _, tc := range []struct {
		name        string
		missingPath []transfer.MissingSelection
	}{
		{name: "path selection", missingPath: []transfer.MissingSelection{{Path: "src/nope"}}},
		{name: "opaque node-ID selection", missingPath: nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			job := publishedMissingSelectionResult(t)
			job.MissingSelections = tc.missingPath
			completed, authority, _ := runSettledSelectionAttempt(
				t,
				SettlementInput{Result: job},
				func(a *retainedAttemptAuthority) { a.closeErr = closeErr },
				false,
			)
			rec := completed.Value.Recovery
			failure, hasFailure := errors.AsType[Failure](completed.Err)
			if authority.discards != 0 || authority.retires != 1 || completed.Outcome != task.OutcomePartial || completed.FailureClass != task.FailureUsage ||
				!hasFailure || failure.Local != LocalSelectionMissing ||
				completed.Value.CleanupScope != CleanupScopeRuntime ||
				rec != (RecoveryOutcome{Retention: RetentionNone, Reason: RecoverySelectionMissing}) ||
				rec.NeedsInspection() || rec.Retryable() || rec.RetryableAfterInspection() ||
				!slices.Equal(completed.Value.MissingSelections, tc.missingPath) ||
				errors.Is(completed.Err, closeErr) || !errors.Is(completed.CleanupError, closeErr) ||
				completed.CleanupClass != task.FailureLocal || completed.LocalCleanupError() == nil ||
				!completed.Settlement.Valid() {
				t.Fatalf("discards=%d retires=%d completion=%+v failure=%+v", authority.discards, authority.retires, completed, failure)
			}
		})
	}
}

func TestTerminalNonRetryableOutcomesRemainNonRetryableWhenAuthorityCloseFails(t *testing.T) {
	closeErr := errors.New("authority close failed")
	t.Run("OutcomeSuccess", func(t *testing.T) {
		completed, authority, records := runSettledSelectionAttempt(
			t,
			SettlementInput{Result: successfulJobResult(t), Retirement: output.OperationRetired},
			func(a *retainedAttemptAuthority) {
				a.retirement = output.OperationRetired
				a.closeErr = closeErr
			},
			false,
		)
		rec := completed.Value.Recovery
		if authority.discards != 0 || completed.Outcome != task.OutcomeSuccess || completed.FailureClass != task.FailureNone ||
			completed.Err != nil || completed.PrimaryOrCleanupError() != nil ||
			completed.Value.CleanupScope != CleanupScopeRuntime ||
			rec != (RecoveryOutcome{Retention: RetentionNone, Reason: RecoveryTransferCompleted}) ||
			rec.NeedsInspection() || rec.Retryable() || rec.RetryableAfterInspection() ||
			!errors.Is(completed.CleanupError, closeErr) || completed.CleanupClass != task.FailureLocal ||
			completed.LocalCleanupError() == nil ||
			!completed.Settlement.Valid() {
			t.Fatalf("discards=%d completion=%+v", authority.discards, completed)
		}
		if eval, found := findDiagnosticRecord(records, "receive.output_recovery_evaluated"); found {
			t.Fatalf("clean OutcomeSuccess emitted unexpected recovery evaluation: %+v", eval)
		}
	})
	t.Run("OutcomeSuccess with output teardown CleanupError", func(t *testing.T) {
		cleanupErr := errors.New("output close failed")
		completed, authority, records := runSettledSelectionAttempt(
			t,
			SettlementInput{Result: successfulJobResult(t), OutputCleanupError: cleanupErr},
			nil,
			false,
		)
		rec := completed.Value.Recovery
		if authority.discards != 0 || completed.Outcome != task.OutcomeFailed || completed.FailureClass != task.FailureLocal ||
			completed.Err != nil ||
			rec != (RecoveryOutcome{Retention: RetentionNone, Reason: RecoveryTransferCompleted}.WithInspectionRequired()) ||
			!rec.NeedsInspection() || rec.Retryable() || rec.RetryableAfterInspection() ||
			!errors.Is(completed.CleanupError, cleanupErr) || completed.CleanupClass != task.FailureLocal ||
			!completed.Settlement.Valid() {
			t.Fatalf("discards=%d completion=%+v", authority.discards, completed)
		}
		eval, found := findDiagnosticRecord(records, "receive.output_recovery_evaluated")
		if !found ||
			eval.Payload().Get("outcome").Text() != task.OutcomeFailed.String() ||
			eval.Payload().Get("reason").Text() != RecoveryTransferCompleted.String() ||
			eval.Payload().Get("retention").Text() != RetentionNone.String() ||
			!eval.Payload().Get("inspection_required").Bool() {
			t.Fatalf("teardown cleanup failure diagnostic = (%+v, %t)", eval, found)
		}
	})
	t.Run("RecoverySourceOmitted", func(t *testing.T) {
		omitted := successfulJobResult(t)
		omitted.Progress.SourceOmittedEntries = 1
		completed, authority, records := runSettledSelectionAttempt(
			t,
			SettlementInput{Result: omitted, Retirement: output.OperationRetired},
			func(a *retainedAttemptAuthority) {
				a.retirement = output.OperationRetired
				a.closeErr = closeErr
			},
			false,
		)
		rec := completed.Value.Recovery
		omittedFailure, hasOmitted := errors.AsType[Failure](completed.Err)
		if authority.discards != 0 || completed.Outcome != task.OutcomePartial || completed.FailureClass != task.FailureLocal ||
			!hasOmitted || omittedFailure.Local != LocalSourceOmitted || errors.Is(completed.Err, closeErr) ||
			completed.Value.CleanupScope != CleanupScopeRuntime ||
			rec != (RecoveryOutcome{Retention: RetentionNone, Reason: RecoverySourceOmitted}) ||
			rec.NeedsInspection() || rec.Retryable() || rec.RetryableAfterInspection() ||
			!errors.Is(completed.CleanupError, closeErr) || completed.CleanupClass != task.FailureLocal ||
			completed.LocalCleanupError() == nil ||
			!completed.Settlement.Valid() {
			t.Fatalf("discards=%d completion=%+v failure=%+v", authority.discards, completed, omittedFailure)
		}
		if eval, found := findDiagnosticRecord(records, "receive.output_recovery_evaluated"); found {
			t.Fatalf("clean RecoverySourceOmitted emitted unexpected recovery evaluation: %+v", eval)
		}
	})
	t.Run("RecoveryInvalidRequest", func(t *testing.T) {
		completed := runOperation(t.Context(), Request{
			Capability:   link.Link{Suite: link.SuiteSenderAuthenticated},
			Connectivity: ConnectivityRelayOnly,
		}, Dependencies{}, func(_ context.Context, _ preparedRequest, _ Dependencies, retained *getOutputPreparation) attemptOutcome {
			retained.authority = &failedOutputAuthority{closeErr: closeErr}
			return preparationAttemptOutcome(preparationOutcome{step: stepInvalidRequest, failure: Failure{Code: FailureCapabilityInvalid}})
		})
		rec := completed.Value.Recovery
		failure, hasFailure := errors.AsType[Failure](completed.Err)
		if completed.Outcome != task.OutcomeFailed || completed.FailureClass != task.FailureUsage ||
			!hasFailure || failure.Code != FailureCapabilityInvalid ||
			rec != (RecoveryOutcome{Retention: RetentionNone, Reason: RecoveryInvalidRequest}.WithInspectionRequired()) ||
			!rec.NeedsInspection() || rec.Retryable() || rec.RetryableAfterInspection() ||
			errors.Is(completed.Err, closeErr) || !errors.Is(completed.CleanupError, closeErr) ||
			completed.CleanupClass != task.FailureLocal || !completed.Settlement.Valid() {
			t.Fatalf("completion=%+v failure=%+v", completed, failure)
		}
	})
}
