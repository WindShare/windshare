//go:build windows || linux || darwin

package receive

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/windshare/windshare/adapters/filesystem"
	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/link"
	"github.com/windshare/windshare/core/session"
	"github.com/windshare/windshare/core/session/protocolsession"
	"github.com/windshare/windshare/core/transfer"
	transferfault "github.com/windshare/windshare/core/transfer/fault"
	"github.com/windshare/windshare/core/transfer/ordinaryoutput"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/engine/internal/task"
	"github.com/windshare/windshare/engine/output"
)

func TestResumeMissingOperationReportsDomainFailureBeforeShapeResolution(t *testing.T) {
	for _, explicit := range []bool{false, true} {
		name := "automatic"
		if explicit {
			name = "selected"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			authority, err := (filesystem.FilesystemOutput{
				RootPath: newCLICertifiedOutputTestRoot(t), CreateRoot: true,
			}).NewOutputAuthority(OutputConfig{})
			if err != nil {
				t.Fatal(err)
			}
			defer authority.Close()
			if err := authority.PrepareDestination(ctx); err != nil {
				t.Fatalf("bind = %v", err)
			}
			var id receivecontract.OperationID
			if explicit {
				id[0] = 1
			}
			resolver := &fixedGetShapeResolver{err: errors.New("missing resume must not resolve a new download")}
			admission, err := resolveGetOutputOperation(
				ctx, authority, resolver, getReopenSelection(t, true, nil), OutputResumeExisting, id,
			)
			if !errors.Is(err, ErrRetainedOutputMissing) || admission.operation.Valid() || resolver.calls != 0 {
				t.Fatalf("missing resume = %+v, %v; shape calls = %d", admission, err, resolver.calls)
			}
			observation := getObservation{observationState: &observationState{}}
			if result := reportGetOutputAdmissionFailure(observation, "", err); result != stepLocalFailure ||
				observation.failureCode != FailureRetainedOutputMissing {
				t.Fatalf("missing resume lost its failure code: %v, %v", result, observation.failureCode)
			}
		})
	}
}

func TestAutomaticSelectionRejectsExplicitNotFoundResult(t *testing.T) {
	resolver := &fixedGetShapeResolver{}
	_, err := resolveGetOutputOperation(context.Background(),
		fixedLookupGetOutputAuthority{lookup: getOutputLookup{Kind: getOutputLookupNotFound}},
		resolver, getReopenSelection(t, true, nil), OutputCreateOrResume, receivecontract.OperationID{})
	if !errors.Is(err, errGetOutputReservationContract) || resolver.calls != 0 {
		t.Fatalf("provider's contradictory result = %v; shape calls = %d", err, resolver.calls)
	}
}

func TestUnmatchedSelectionFailsBeforeCreatingOperationOrOutputArtifacts(t *testing.T) {
	ctx := context.Background()
	outDir := newCLICertifiedOutputTestRoot(t)
	userFolder := filepath.Join(outDir, "windshare")
	if err := os.Mkdir(userFolder, 0o755); err != nil {
		t.Fatal(err)
	}

	authority, err := (filesystem.FilesystemOutput{
		RootPath: outDir, CreateRoot: true,
	}).NewOutputAuthority(OutputConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer authority.Close()
	if err := authority.PrepareDestination(ctx); err != nil {
		t.Fatalf("bind = %v", err)
	}

	unmatched, err := ordinaryoutput.NewUnmatchedSelectionError([]string{"tree/nested/missing.txt", "missing-root"})
	if err != nil {
		t.Fatal(err)
	}
	resolver := &fixedGetShapeResolver{err: unmatched}
	selection := getReopenSelection(t, false, []string{"missing-root", "tree/nested/missing.txt"})
	admission, resolveErr := resolveGetOutputOperation(
		ctx, authority, resolver, selection, OutputCreateOrResume, receivecontract.OperationID{},
	)
	if !errors.Is(resolveErr, ordinaryoutput.ErrSelectionUnmatched) || admission.operation.Valid() || resolver.calls != 1 {
		t.Fatalf("resolveGetOutputOperation = (%+v, %v), calls=%d", admission, resolveErr, resolver.calls)
	}

	// Because CreateOperation was never called, neither .windshare-tmp nor any
	// synthetic result folder exists, and the user's pre-existing folder stays intact.
	entries, err := os.ReadDir(outDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "windshare" || !entries[0].IsDir() {
		t.Fatalf("unexpected entries in %s after unmatched selection: %v", outDir, entries)
	}
	if _, err := os.Lstat(filepath.Join(outDir, ".windshare-tmp")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("unmatched selection created control directory: %v", err)
	}

	stream, err := diagnostics.NewStream(8, nil)
	if err != nil {
		t.Fatal(err)
	}
	var sessionID protocolsession.ProtocolSessionID
	sessionID[0] = 0x5a
	sessionID[15] = 0xa5
	observation := getObservation{
		observationState: &observationState{
			control: task.Control{Diagnostics: stream.Sink()},
		},
		session: sessionID,
	}
	step := reportGetOutputAdmissionFailure(observation, outDir, resolveErr)
	stream.Close()

	failure := observation.failureSnapshot()
	if step != stepInvalidRequest || failure.Local != LocalSelectionMissing || !errors.Is(failure.Cause, ordinaryoutput.ErrSelectionUnmatched) {
		t.Fatalf("step=%v failure=%+v", step, failure)
	}
	var sawDiagnostic bool
	wantSession := diagnostics.Identity(sessionID[:]).Text()
	for rec := range stream.Records() {
		if rec.Name() == "receive.selection_unmatched" {
			sawDiagnostic = true
			if got := rec.Payload().Get("missing_selection_count").Uint(); got != 2 {
				t.Fatalf("missing_selection_count = %d, want 2", got)
			}
			if got := rec.Correlation().Get("protocol_session_id").Text(); got != wantSession {
				t.Fatalf("protocol_session_id = %q, want %q", got, wantSession)
			}
		}
	}
	if !sawDiagnostic {
		t.Fatal("missing receive.selection_unmatched diagnostic record")
	}

	// Zero session IDs must not emit a bogus all-zeros correlation value.
	zeroStream, err := diagnostics.NewStream(8, nil)
	if err != nil {
		t.Fatal(err)
	}
	reportGetOutputAdmissionFailure(getObservation{
		observationState: &observationState{control: task.Control{Diagnostics: zeroStream.Sink()}},
	}, outDir, resolveErr)
	zeroStream.Close()
	for rec := range zeroStream.Records() {
		if rec.Name() == "receive.selection_unmatched" && rec.Correlation().Get("protocol_session_id").Present() {
			t.Fatalf("zero session emitted protocol_session_id correlation: %+v", rec.Correlation())
		}
	}

	// Even if the share stops during teardown, preparation settlement must keep
	// missing-selection usage semantics, keep Transfer strictly zero, and never
	// prompt for pause recovery.
	failureWithTeardownStop := failure
	failureWithTeardownStop.Cause = errors.Join(failure.Cause, relayset.ErrReceiverShareStopped)
	prompts := 0
	completed := runOperation(ctx, Request{
		Capability:   link.Link{Suite: link.SuiteSenderAuthenticated},
		Connectivity: ConnectivityRelayOnly,
		Only:         []string{"missing-root", "tree/nested/missing.txt"},
		Destination:  outDir,
		OnPause: func(context.Context, Pause) (RecoveryAction, error) {
			prompts++
			return RecoveryExit, nil
		},
	}, Dependencies{}, func(_ context.Context, _ preparedRequest, _ Dependencies, _ *getOutputPreparation) attemptOutcome {
		return preparationAttemptOutcome(preparationOutcome{
			step:        step,
			failure:     failureWithTeardownStop,
			destination: outDir,
		})
	})
	if prompts != 0 || completed.Outcome != task.OutcomeFailed || completed.FailureClass != task.FailureUsage ||
		completed.Value.Recovery != (RecoveryOutcome{Retention: RetentionNone, Reason: RecoverySelectionMissing}) ||
		!completed.Value.Operation.IsZero() || !completed.Value.Job.IsZero() ||
		completed.Value.Destination != outDir ||
		!slices.Equal(completed.Value.MissingSelections, []transfer.MissingSelection{{Path: "missing-root"}, {Path: "tree/nested/missing.txt"}}) ||
		completed.Value.Transfer.Outcome != 0 || completed.Value.Transfer.MissingSelections != nil {
		t.Fatalf("completed=%+v prompts=%d", completed, prompts)
	}

	// A cleanup error forces OutcomeFailed and inspection while preserving the
	// primary missing-selection failure, usage class, missing paths, reason,
	// and teardown share-stop suppression orthogonally.
	wantMissing := []transfer.MissingSelection{{Path: "missing-root"}, {Path: "tree/nested/missing.txt"}}
	cleanupErr := errors.New("cleanup failed")
	peerStop := peerSessionTerminalError(t, session.SessionStoppedCode)
	enrichedStep, enrichedPeerStop := enrichPreparationFailure(step, failure, preparationFailureEvidence{
		peerStop:  peerStop,
		relayStop: relayset.ErrReceiverShareStopped,
	})
	for _, tc := range []struct {
		name         string
		step         stepOutcome
		prepFailure  Failure
		wantStopDiag error
	}{
		{name: "plain cleanup failure", step: step, prepFailure: failure},
		{name: "cleanup failure with relay share stop", step: step, prepFailure: failureWithTeardownStop, wantStopDiag: relayset.ErrReceiverShareStopped},
		{name: "cleanup failure with enriched sender share stop", step: enrichedStep, prepFailure: enrichedPeerStop, wantStopDiag: peerStop},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cleanupSettled := settlePreparationFailure(tc.step, tc.prepFailure, nil, cleanupErrors{output: cleanupErr})
			settledFailure, hasFailure := errors.AsType[Failure](cleanupSettled.Err)
			if cleanupSettled.Outcome != task.OutcomeFailed ||
				cleanupSettled.FailureClass != task.FailureUsage ||
				!hasFailure || settledFailure.Local != LocalSelectionMissing ||
				errors.Is(cleanupSettled.Err, cleanupErr) ||
				!errors.Is(cleanupSettled.CleanupError, cleanupErr) ||
				cleanupSettled.CleanupClass != task.FailureLocal ||
				!cleanupSettled.Settlement.Valid() ||
				cleanupSettled.Value.Recovery != (RecoveryOutcome{Retention: RetentionNone, Reason: RecoverySelectionMissing}.WithInspectionRequired()) ||
				cleanupSettled.Value.Recovery.RetryableAfterInspection() ||
				!slices.Equal(cleanupSettled.Value.MissingSelections, wantMissing) {
				t.Fatalf("cleanupSettled=%+v failure=%+v", cleanupSettled, settledFailure)
			}
			if tc.wantStopDiag != nil && !errors.Is(cleanupSettled.Err, tc.wantStopDiag) {
				t.Fatalf("cleanupSettled.Err dropped diagnostic stop cause: %v", cleanupSettled.Err)
			}
		})
	}
	closeErr := errors.New("authority close failed")
	authorityCloseSettled := runOperation(ctx, Request{
		Capability:   link.Link{Suite: link.SuiteSenderAuthenticated},
		Connectivity: ConnectivityRelayOnly,
		Only:         []string{"missing-root"},
		Destination:  outDir,
	}, Dependencies{}, func(_ context.Context, _ preparedRequest, _ Dependencies, retained *getOutputPreparation) attemptOutcome {
		retained.authority = &failedOutputAuthority{closeErr: closeErr}
		return preparationAttemptOutcome(preparationOutcome{
			step:    step,
			failure: failureWithTeardownStop,
		})
	})
	authorityFailure, hasAuthorityFailure := errors.AsType[Failure](authorityCloseSettled.Err)
	if !errors.Is(authorityCloseSettled.CleanupError, closeErr) ||
		errors.Is(authorityCloseSettled.Err, closeErr) ||
		authorityCloseSettled.CleanupClass != task.FailureLocal ||
		!authorityCloseSettled.Settlement.Valid() ||
		authorityCloseSettled.Outcome != task.OutcomeFailed ||
		authorityCloseSettled.FailureClass != task.FailureUsage ||
		!hasAuthorityFailure || authorityFailure.Local != LocalSelectionMissing ||
		authorityCloseSettled.Value.Recovery != (RecoveryOutcome{Retention: RetentionNone, Reason: RecoverySelectionMissing}.WithInspectionRequired()) ||
		authorityCloseSettled.Value.Recovery.RetryableAfterInspection() ||
		!slices.Equal(authorityCloseSettled.Value.MissingSelections, wantMissing) {
		t.Fatalf("authorityCloseSettled=%+v failure=%+v", authorityCloseSettled, authorityFailure)
	}
	transferCleanupErr := errors.New("cleanup failed")
	transferCleanupSettled, err := Settle(SettlementInput{
		Result: transfer.JobResult{
			Outcome:                    transfer.DirectTreeOutcomePartial,
			SelectionFailureReason:     transfer.SelectionFailureTargetMissing,
			SelectionResolutionFailure: transfer.ErrSelectionTargetMissing,
			MissingSelections:          []transfer.MissingSelection{{Path: "missing-root"}},
			Progress:                   transfer.ReceiveProgressSnapshot{Discovery: transfer.DiscoveryComplete, CountersExact: true},
		},
		OutputCleanupError: transferCleanupErr,
	})
	transferFailure, hasTransferFailure := errors.AsType[Failure](transferCleanupSettled.Err)
	if err != nil || transferCleanupSettled.Outcome != task.OutcomeFailed ||
		transferCleanupSettled.FailureClass != task.FailureUsage ||
		!hasTransferFailure || transferFailure.Local != LocalSelectionMissing ||
		errors.Is(transferCleanupSettled.Err, transferCleanupErr) ||
		!errors.Is(transferCleanupSettled.CleanupError, transferCleanupErr) ||
		transferCleanupSettled.CleanupClass != task.FailureLocal ||
		!transferCleanupSettled.Settlement.Valid() ||
		transferCleanupSettled.Value.Recovery.Reason != RecoverySelectionMissing ||
		!transferCleanupSettled.Value.Recovery.NeedsInspection() ||
		transferCleanupSettled.Value.Recovery.RetryableAfterInspection() ||
		!slices.Equal(transferCleanupSettled.Value.MissingSelections, []transfer.MissingSelection{{Path: "missing-root"}}) {
		t.Fatalf("transferCleanupSettled=%+v failure=%+v err=%v", transferCleanupSettled, transferFailure, err)
	}

	// Transfer settlement only exposes MissingSelections when discovery proves
	// absence, and keeps it when source drift coexists with proved absence.
	for _, unproved := range []transfer.JobResult{
		{
			Outcome:                    transfer.DirectTreeOutcomePaused,
			SelectionFailureReason:     transfer.SelectionFailureTargetMissing,
			SelectionResolutionFailure: transfer.ErrSelectionTargetMissing,
			MissingSelections:          []transfer.MissingSelection{{Path: "missing-root"}},
			Progress:                   transfer.ReceiveProgressSnapshot{Discovery: transfer.DiscoveryComplete, CountersExact: true},
		},
		{
			Outcome:                    transfer.DirectTreeOutcomePartial,
			SelectionFailureReason:     transfer.SelectionFailureTargetMissing,
			SelectionResolutionFailure: transfer.ErrSelectionTargetMissing,
			MissingSelections:          []transfer.MissingSelection{{Path: "missing-root"}},
			Progress:                   transfer.ReceiveProgressSnapshot{Discovery: transfer.DiscoveryComplete, CountersExact: false},
		},
		{
			Outcome:                    transfer.DirectTreeOutcomePartial,
			SelectionResolutionFailure: spoofedMissingSelectionError{},
			MissingSelections:          []transfer.MissingSelection{{Path: "missing-root"}},
			Progress:                   transfer.ReceiveProgressSnapshot{Discovery: transfer.DiscoveryComplete, CountersExact: true},
		},
	} {
		settled, settleErr := Settle(SettlementInput{Result: unproved})
		if settleErr != nil || settled.Value.MissingSelections != nil {
			t.Fatalf("unproved missing selection leaked paths: settled=%+v err=%v", settled, settleErr)
		}
	}
	driftFault, err := transferfault.NewSource(transferfault.ScopeFileLocal, transferfault.SourceRevisionChanged)
	if err != nil {
		t.Fatal(err)
	}
	driftWithMissing, err := Settle(SettlementInput{
		Result: transfer.JobResult{
			Outcome:                    transfer.DirectTreeOutcomePartial,
			SourceDriftFault:           driftFault,
			SelectionFailureReason:     transfer.SelectionFailureTargetMissing,
			SelectionResolutionFailure: transfer.ErrSelectionTargetMissing,
			MissingSelections:          []transfer.MissingSelection{{Path: "missing-root"}},
			Progress:                   transfer.ReceiveProgressSnapshot{Discovery: transfer.DiscoveryComplete, CountersExact: true},
		},
	})
	if err != nil || driftWithMissing.Value.Recovery.Reason != RecoverySelectionMissing ||
		!slices.Equal(driftWithMissing.Value.MissingSelections, []transfer.MissingSelection{{Path: "missing-root"}}) {
		t.Fatalf("driftWithMissing=%+v err=%v", driftWithMissing, err)
	}

	// Failure setters on observationState must replace mutually exclusive fields
	// and Cause atomically so no stale state leaks across steps.
	ownershipErr := errors.New("ownership")
	observation.failCode(stepLocalFailure, FailureOutputOwnership, ownershipErr)
	if snap := observation.failureSnapshot(); snap.Local != LocalFailureNone || snap.Code != FailureOutputOwnership || snap.Cause != ownershipErr {
		t.Fatalf("failCode retained stale failure fields: %+v", snap)
	}
	observation.failLocal(stepInvalidRequest, LocalSelectionMissing, resolveErr)
	if snap := observation.failureSnapshot(); snap.Local != LocalSelectionMissing || snap.Code != 0 || snap.Cause != resolveErr {
		t.Fatalf("failLocal retained stale failure code: %+v", snap)
	}
	plainErr := errors.New("plain")
	observation.fail(stepLocalFailure, plainErr)
	if snap := observation.failureSnapshot(); snap.Local != LocalFailureNone || snap.Code != 0 || snap.Cause != plainErr {
		t.Fatalf("fail retained stale discriminants: %+v", snap)
	}
}

type sessionIDTransferDeps struct {
	getTransferDependencies
	sessionID protocolsession.ProtocolSessionID
}

func (deps sessionIDTransferDeps) ProtocolSessionID() protocolsession.ProtocolSessionID {
	return deps.sessionID
}

func TestCurrentProtocolSessionIDPrefersContinuationSession(t *testing.T) {
	var replaced protocolsession.ProtocolSessionID
	replaced[0] = 0x77
	got := currentProtocolSessionID(sessionIDTransferDeps{sessionID: replaced}, nil)
	if got != replaced {
		t.Fatalf("currentProtocolSessionID = %x, want %x", got, replaced)
	}
}

func TestLateDestinationBindingFailurePreservesDisplayRoot(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	outDir := filepath.Join(base, "deferred", "dest")

	authority, err := (filesystem.FilesystemOutput{
		RootPath: outDir, CreateRoot: true,
	}).NewOutputAuthority(OutputConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer authority.Close()
	if err := authority.PrepareDestination(ctx); err != nil {
		t.Fatalf("PrepareDestination: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(base, "deferred")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("PrepareDestination created deferred output tree early: err=%v", err)
	}

	// Replace the deferred target with a regular file before SelectOperation.
	if err := os.MkdirAll(filepath.Dir(outDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outDir, []byte("file"), 0o600); err != nil {
		t.Fatal(err)
	}

	resolver := &fixedGetShapeResolver{err: errors.New("late binding failure must stop before shape resolution")}
	_, resolveErr := resolveGetOutputOperation(
		ctx, authority, resolver, getReopenSelection(t, true, nil), OutputCreateOrResume, receivecontract.OperationID{},
	)
	diag, ok := output.FindDiagnostic(resolveErr)
	if !ok || diag.Stage != output.FailureDestinationBinding || diag.DestinationBinding != output.DestinationBindingNotADirectory {
		t.Fatalf("FindDiagnostic(%v) = (%+v, %t), want destination_binding/not_a_directory", resolveErr, diag, ok)
	}

	observation := getObservation{observationState: &observationState{}}
	step := reportGetOutputAdmissionFailure(observation, outDir, resolveErr)
	snap := observation.failureSnapshot()
	if step != stepLocalFailure || snap.Destination != outDir {
		t.Fatalf("step=%v snap=%+v, want stepLocalFailure with destination=%q", step, snap, outDir)
	}
	peerStop := peerSessionTerminalError(t, session.SessionStoppedCode)
	enrichedStep, enriched := enrichPreparationFailure(step, snap, preparationFailureEvidence{
		admissionErr: errReceiverP2PPathUnavailable,
		peerStop:     peerStop,
	})
	if enrichedStep != stepLocalFailure || enriched.Destination != outDir {
		t.Fatalf("enrichPreparationFailure overwrote late destination binding failure: step=%v failure=%+v", enrichedStep, enriched)
	}
	settled := settlePreparationFailure(enrichedStep, enriched, nil, cleanupErrors{})
	settledFailure, ok := errors.AsType[Failure](settled.Err)
	if !ok || settled.FailureClass != task.FailureLocal || settledFailure.Code != 0 ||
		settledFailure.Destination != outDir || settled.Value.Recovery.ShareStop != ShareStopSender {
		t.Fatalf("settlePreparationFailure masked late destination binding with share stop: class=%v stop=%v failure=%+v",
			settled.FailureClass, settled.Value.Recovery.ShareStop, settledFailure)
	}
	if diag, ok := output.FindDiagnostic(settled.Err); !ok || diag.Stage != output.FailureDestinationBinding ||
		diag.DestinationBinding != output.DestinationBindingNotADirectory {
		t.Fatalf("settled error lost destination binding diagnostic: %+v (%t)", diag, ok)
	}
}
