package cli

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/windshare/windshare/cmd/wind/internal/terminalcanvas"
	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/content"
	"github.com/windshare/windshare/core/session"
	"github.com/windshare/windshare/core/session/protocolsession"
	"github.com/windshare/windshare/core/transfer"
	transferfault "github.com/windshare/windshare/core/transfer/fault"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/core/transfer/revisionwait"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/internal/diaglog"
)

func newGetReportingRuntime(t *testing.T, interactive, verbose bool) (*commandRuntime, *bytes.Buffer) {
	t.Helper()
	stderr := &bytes.Buffer{}
	app := &App{
		Stderr: stderr,
		terminalCapabilities: terminalcanvas.CapabilityProviderFunc(func() terminalcanvas.Capabilities {
			return terminalcanvas.Capabilities{Interactive: interactive, Unicode: false, Columns: 500}
		}),
	}
	runtime, err := app.newCommandRuntime(
		commandGet,
		observationOptions{verbose: verbose},
	)
	if err != nil {
		t.Fatal(err)
	}
	return runtime, stderr
}

func newGetReportingIDs(t *testing.T) (receivecontract.OperationID, transfer.TransferJobID) {
	t.Helper()
	receiveID, err := receivecontract.OperationIDFromBytes(bytes.Repeat([]byte{1}, 16))
	if err != nil {
		t.Fatal(err)
	}
	jobID, err := transfer.TransferJobIDFromBytes(bytes.Repeat([]byte{2}, 16))
	if err != nil {
		t.Fatal(err)
	}
	return receiveID, jobID
}

func TestGetResultUsesAuthorityDestinationAndHumanOutcomeVocabulary(t *testing.T) {
	runtime, stderr := newGetReportingRuntime(t, false, false)
	published, err := transfer.NewDirectTreeSettlement(transfer.DirectTreeSettlementSuccess)
	if err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(t.TempDir(), "report (1).txt")
	result := transfer.JobResult{
		Outcome: transfer.DirectTreeOutcomeSuccess, Settlement: published, SucceededFiles: 1,
		Progress: transfer.ReceiveProgressSnapshot{
			Discovery: transfer.DiscoveryComplete, CountersExact: true,
			DiscoveredFiles: 1, DiscoveredBytes: 7, VerifiedBytes: 7,
			PublishedFiles: 1, PublishedBytes: 7, NewlyVerifiedBytes: 3,
			FileOutcomes: transfer.FileOutcomeSummary{DownloadedFiles: 1},
		},
	}
	startedAt := runtime.Clock().Now().Add(-2 * time.Second)
	if code := (&App{}).reportTransferResultWithAdmission(
		t, t.Context(), result, nil, nil, nil,
		destination, true, startedAt, runtime,
	); code != ExitOK {
		t.Fatalf("exit=%d", code)
	}
	runtime.Close()
	output := stderr.String()
	for _, want := range []string{"Download completed", "Destination: " + destination, "1 downloaded", "7 B"} {
		if !strings.Contains(output, want) {
			t.Fatalf("stderr=%q missing %q", output, want)
		}
	}
	if strings.Contains(output, "result=") || strings.Contains(output, "completed_files=") {
		t.Fatalf("stderr retained internal ledger: %q", output)
	}
}

func TestGetNonSuccessNeverUsesCompletedWordingAndKeepsOutcomeCounts(t *testing.T) {
	runtime, stderr := newGetReportingRuntime(t, false, false)
	settlement, err := transfer.NewDirectTreeSettlement(transfer.DirectTreeSettlementPartial)
	if err != nil {
		t.Fatal(err)
	}
	result := transfer.JobResult{
		Outcome: transfer.DirectTreeOutcomePartial, Settlement: settlement,
		Progress: transfer.ReceiveProgressSnapshot{
			Discovery: transfer.DiscoveryComplete, CountersExact: true,
			DiscoveredFiles: 6,
			FileOutcomes: transfer.FileOutcomeSummary{
				DownloadedFiles: 1, ResumedFiles: 1, PausedFiles: 1,
				CollisionFiles: 1, ItemBlockedFiles: 1, FailedFiles: 1,
			},
		},
	}
	if code := (&App{}).reportTransferResultWithAdmission(
		t, t.Context(), result, nil, nil, nil,
		t.TempDir(), false, runtime.Clock().Now(), runtime,
	); code != ExitFailure {
		t.Fatalf("exit=%d", code)
	}
	runtime.Close()
	output := stderr.String()
	if strings.Contains(output, "Download completed") {
		t.Fatalf("partial result used success wording: %q", output)
	}
	for _, want := range []string{"partial", "1 downloaded", "1 resumed", "1 paused", "1 collision", "1 item-blocked", "1 failed"} {
		if !strings.Contains(output, want) {
			t.Fatalf("stderr=%q missing %q", output, want)
		}
	}
}

func TestGetCapacityBudgetPauseReportsResumableJobWithoutFileFailure(t *testing.T) {
	runtime, stderr := newGetReportingRuntime(t, false, false)
	settlement, err := transfer.NewDirectTreeSettlement(transfer.DirectTreeSettlementPaused)
	if err != nil {
		t.Fatal(err)
	}
	faultValue, err := transferfault.NewSession(
		transferfault.ScopeOutputPause,
		transferfault.SessionResourceBudget,
	)
	if err != nil {
		t.Fatal(err)
	}
	result := transfer.JobResult{
		Outcome: transfer.DirectTreeOutcomePaused, Settlement: settlement,
		TerminationFault: faultValue,
		Progress: transfer.ReceiveProgressSnapshot{
			Discovery: transfer.DiscoveryComplete, CountersExact: true,
			CapacityWait: revisionwait.Snapshot{
				AccumulatedWait: revisionwait.DefaultWaitBudget, Attempts: 4,
			},
		},
	}
	code := (&App{}).reportTransferResultWithAdmission(
		t, t.Context(), result, nil, nil, nil,
		t.TempDir(), false, runtime.Clock().Now(), runtime,
	)
	runtime.Close()
	output := stderr.String()
	if code != ExitFailure || !strings.Contains(output, "Download paused") ||
		!strings.Contains(output, "0 downloaded") || strings.Contains(output, "1 failed") {
		t.Fatalf("capacity-budget pause exit=%d output=%q", code, output)
	}
}

func TestGetResultIntegrationPreservesEveryNonSuccessExitClass(t *testing.T) {
	driftFault, err := transferfault.NewSource(
		transferfault.ScopeFileLocal,
		transferfault.SourceRevisionChanged,
	)
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name         string
		result       transfer.JobResult
		admissionErr error
		wantExit     int
		wantText     string
	}{
		{
			name: "paused local",
			result: transfer.JobResult{
				Outcome: transfer.DirectTreeOutcomePaused, TerminationCause: context.Canceled,
			},
			wantExit: ExitFailure, wantText: "Download paused",
		},
		{
			name: "failed network",
			result: transfer.JobResult{
				Outcome: transfer.DirectTreeOutcomeFailed, TerminationCause: errors.New("private network detail"),
			},
			admissionErr: errors.New("private admission detail"),
			wantExit:     ExitNetwork, wantText: "Download failed",
		},
		{
			name: "source drift",
			result: transfer.JobResult{
				Outcome: transfer.DirectTreeOutcomePartial, SourceDriftFault: driftFault,
			},
			wantExit: ExitDrift, wantText: "because the source changed",
		},
		{
			name: "proven missing selection",
			result: transfer.JobResult{
				Outcome: transfer.DirectTreeOutcomePartial,
				Progress: transfer.ReceiveProgressSnapshot{
					Discovery: transfer.DiscoveryComplete, CountersExact: true,
				},
				SelectionFailureReason:     transfer.SelectionFailureTargetMissing,
				SelectionResolutionFailure: transfer.ErrSelectionTargetMissing,
			},
			wantExit: ExitUsage, wantText: "selected content was not found",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			runtime, stderr := newGetReportingRuntime(t, false, false)
			code := (&App{}).reportTransferResultWithAdmission(
				t, t.Context(), test.result, test.admissionErr, nil, nil,
				t.TempDir(), false, runtime.Clock().Now(), runtime,
			)
			runtime.Close()
			if code != test.wantExit {
				t.Fatalf("exit=%d want=%d stderr=%q", code, test.wantExit, stderr.String())
			}
			output := stderr.String()
			if !strings.Contains(output, test.wantText) || strings.Contains(output, "Download completed") ||
				strings.Contains(output, "private network detail") || strings.Contains(output, "private admission detail") {
				t.Fatalf("non-success output=%q want=%q", output, test.wantText)
			}
		})
	}
}

func TestGetProgressProjectsVerifiedAndNewBytesWithoutLegacyMeasure(t *testing.T) {
	runtime, stderr := newGetReportingRuntime(t, true, false)
	receiveID, jobID := newGetReportingIDs(t)
	runtime.ObserveEngine(engine.Observation{Event: engine.TransferProgress{
		Operation: receiveID,
		Job:       jobID,
		Snapshot: transfer.ReceiveProgressSnapshot{
			Discovery: transfer.DiscoveryOpen, CountersExact: true,
			DiscoveredFiles: 2, DiscoveredBytes: 10, VerifiedBytes: 4, NewlyVerifiedBytes: 1,
		},
	}})
	runtime.Close()
	output := stderr.String()
	if strings.Contains(output, "%") || !strings.Contains(output, "Discovering") || !strings.Contains(output, "10 B ready") {
		t.Fatalf("open discovery progress=%q", output)
	}
}

type getHostileError struct{ secret string }

func (getHostileError) Error() string { panic("provider Error must not be rendered") }

func TestGetFailureProjectionDoesNotRenderProviderText(t *testing.T) {
	runtime, stderr := newGetReportingRuntime(t, false, false)
	secret := "provider-secret-and-local-path"
	runtime.StageCommandFailure(ExitFailure, classifyFailure(getHostileError{secret: secret}))
	runtime.Close()
	if strings.Contains(stderr.String(), secret) || !strings.Contains(stderr.String(), "unexpected") {
		t.Fatalf("unsafe failure output=%q", stderr.String())
	}
}

func TestGetWarningUsesClosedFailureVocabulary(t *testing.T) {
	runtime, stderr := newGetReportingRuntime(t, false, false)
	runtime.ObserveEngine(engine.Observation{Event: engine.Warning{Failure: engine.Failure{Code: engine.FailureOutputFailed}}})
	runtime.Close()
	if output := stderr.String(); !strings.Contains(output, "Warning") || !strings.Contains(output, "destination") {
		t.Fatalf("warning=%q", output)
	}
}

func TestGetTraceRuntimeFailureCannotReclassifySuccess(t *testing.T) {
	stderr := &bytes.Buffer{}
	recorder := newFakeUserTrace(diaglog.RunStatus{WriterFailed: true})
	app := &App{
		Stderr: stderr,
		terminalCapabilities: terminalcanvas.CapabilityProviderFunc(func() terminalcanvas.Capabilities {
			return terminalcanvas.Capabilities{Columns: 500}
		}),
		openUserTrace: func(diaglog.Target, string, diaglog.RunOptions) (runTraceRecorder, error) {
			return recorder, nil
		},
	}
	runtime, err := app.newCommandRuntime(
		commandGet,
		testExactTraceOptions(filepath.Join(t.TempDir(), "get.ndjson")),
	)
	if err != nil {
		t.Fatal(err)
	}
	settlement, err := transfer.NewDirectTreeSettlement(transfer.DirectTreeSettlementSuccess)
	if err != nil {
		t.Fatal(err)
	}
	result := transfer.JobResult{
		Outcome: transfer.DirectTreeOutcomeSuccess, Settlement: settlement,
		Progress: transfer.ReceiveProgressSnapshot{
			Discovery: transfer.DiscoveryComplete, CountersExact: true,
		},
	}
	code := app.reportTransferResultWithAdmission(
		t, t.Context(), result, nil, nil, nil,
		t.TempDir(), false, runtime.Clock().Now(), runtime,
	)
	runtime.Close()
	if code != ExitOK {
		t.Fatalf("trace runtime failure changed exit=%d", code)
	}
	output := stderr.String()
	if !strings.Contains(output, "Download completed") || !strings.Contains(output, "Trace is incomplete") {
		t.Fatalf("trace failure output=%q", output)
	}
}

func (a *App) reportTransferResultWithAdmission(
	t *testing.T,
	ctx context.Context,
	result transfer.JobResult,
	admissionErr error,
	runtimeErr error,
	connectionErr error,
	destination string,
	destinationAdjusted bool,
	startedAt time.Time,
	runtime *commandRuntime,
) int {
	t.Helper()
	receiveID, jobID := newGetReportingIDs(t)
	now := runtime.Clock().Now()
	elapsed := max(now.Sub(startedAt), 0)
	settled, err := engine.SettleReceive(engine.ReceiveSettlementInput{
		Result: result, AdmissionError: admissionErr,
		RuntimeError: runtimeErr, ConnectionError: connectionErr, ContextError: ctx.Err(),
		Elapsed: elapsed, Destination: destination,
		DestinationAdjusted: destinationAdjusted,
		Operation:           receiveID,
		Job:                 jobID,
	})
	if err != nil {
		t.Fatal(err)
	}
	return a.reportEngineReceive(settled, receiveReportContext{}, runtime, nil)
}

func TestMissingSelectionEchoesTypedOnlyValuesInCommandLineOrder(t *testing.T) {
	const hint = "--only paths start with the shared file or folder name (<name>/...) and are case-sensitive."
	many := receiveSelection{}
	var manyMissing []transfer.MissingSelection
	for index := range maxReportedMissingSelections + 3 {
		path := fmt.Sprintf("file-%02d", index)
		many.paths, many.typed = append(many.paths, path), append(many.typed, path+"/")
		manyMissing = append(manyMissing, transfer.MissingSelection{Path: path})
	}
	manyLines := []string{"Not found in this share:"}
	for _, typed := range many.typed[:maxReportedMissingSelections] {
		manyLines = append(manyLines, fmt.Sprintf("  --only %q", typed))
	}
	tests := []struct {
		name      string
		selection receiveSelection
		missing   []transfer.MissingSelection
		wantLines []string
		absent    []string
	}{
		{
			name: "typed spelling and order, present target unnamed",
			selection: receiveSelection{
				paths: []string{"d/nope", "d/a b.txt", "a b.txt"},
				typed: []string{"d/nope", "d/a b.txt", "a b.txt/"},
			},
			missing:   []transfer.MissingSelection{{Path: "a b.txt"}, {Path: "d/nope"}},
			wantLines: []string{"Not found in this share:", `  --only "d/nope"`, `  --only "a b.txt/"`, hint},
			absent:    []string{`"d/a b.txt"`, `--only "a b.txt"` + "\n", "omitted"},
		},
		{
			name:    "opaque node-ID miss names no paths",
			missing: nil, absent: []string{"Not found in this share", hint},
		},
		{
			name:      "long selection is capped",
			selection: many, missing: manyMissing,
			wantLines: append(manyLines, "  3 more omitted.", hint),
			absent:    []string{fmt.Sprintf("%q", many.typed[maxReportedMissingSelections])},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			stderr := &bytes.Buffer{}
			app := &App{Stderr: stderr, terminalCapabilities: terminalcanvas.CapabilityProviderFunc(func() terminalcanvas.Capabilities {
				return terminalcanvas.Capabilities{Columns: 500}
			})}
			runtime, err := app.newCommandRuntime(commandGet, observationOptions{})
			if err != nil {
				t.Fatal(err)
			}
			settled, err := engine.SettleReceive(engine.ReceiveSettlementInput{
				Result: transfer.JobResult{
					Outcome:                    transfer.DirectTreeOutcomePartial,
					Progress:                   transfer.ReceiveProgressSnapshot{Discovery: transfer.DiscoveryComplete, CountersExact: true},
					SelectionFailureReason:     transfer.SelectionFailureTargetMissing,
					SelectionResolutionFailure: transfer.ErrSelectionTargetMissing,
					MissingSelections:          test.missing,
				},
				Destination: t.TempDir(),
			})
			if err != nil {
				t.Fatal(err)
			}
			code := app.reportEngineReceive(settled, receiveReportContext{selection: test.selection}, runtime, nil)
			runtime.Close()
			output := stderr.String()
			want := strings.Join(append(test.wantLines, "Correct --only and run wind get with the intended selection."), "\n") + "\n"
			if code != ExitUsage || !strings.Contains(output, want) || !strings.Contains(output, "selected content was not found") {
				t.Fatalf("exit=%d stderr=%q\nwant block=%q", code, output, want)
			}
			for _, unwanted := range test.absent {
				if strings.Contains(output, unwanted) {
					t.Fatalf("stderr=%q contains %q", output, unwanted)
				}
			}
		})
	}
}

func TestUnmatchedSelectionPreparationFailureReportsMissingPathsWithoutPartialTransfer(t *testing.T) {
	const hint = "--only paths start with the shared file or folder name (<name>/...) and are case-sensitive."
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
	runtime, err := app.newCommandRuntime(commandGet, testExactTraceOptions(filepath.Join(t.TempDir(), "unmatched.ndjson")))
	if err != nil {
		t.Fatal(err)
	}
	selection := receiveSelection{
		paths: []string{"tree/nested/missing.txt", "missing-root"},
		typed: []string{"tree/nested/missing.txt", "missing-root/"},
	}
	completion := engine.TaskCompletion[engine.ReceiveResult]{
		Outcome:      engine.OutcomeFailed,
		FailureClass: engine.FailureUsage,
		Err:          engine.ReceiveFailure{Local: engine.ReceiveLocalSelectionMissing},
		Value: engine.ReceiveResult{
			Destination: t.TempDir(),
			Recovery: engine.ReceiveRecoveryOutcome{
				Retention: engine.ReceiveRetentionNone,
				Reason:    engine.ReceiveRecoverySelectionMissing,
			},
			MissingSelections: []transfer.MissingSelection{{Path: "missing-root"}, {Path: "tree/nested/missing.txt"}},
		},
	}
	code := app.reportEngineReceive(completion, receiveReportContext{selection: selection}, runtime, nil)
	runtime.Close()
	output := stderr.String()
	wantBlock := strings.Join([]string{
		"Not found in this share:",
		`  --only "tree/nested/missing.txt"`,
		`  --only "missing-root/"`,
		hint,
		"Correct --only and run wind get with the intended selection.",
	}, "\n") + "\n"
	if code != ExitUsage || !strings.Contains(output, wantBlock) || !strings.Contains(output, "Error: The selected content was not found.") {
		t.Fatalf("exit=%d stderr=%q\nwant=%q", code, output, wantBlock)
	}
	for _, unwanted := range []string{"Saved partials", "Download finished partially"} {
		if strings.Contains(output, unwanted) {
			t.Fatalf("stderr=%q unexpectedly contains %q", output, unwanted)
		}
	}
	var sawCommandFailed, sawTransferSettled bool
	for _, rec := range recorder.recorded() {
		switch rec.Event {
		case "command_failed":
			sawCommandFailed = true
		case "transfer_settled":
			sawTransferSettled = true
		}
	}
	if !sawCommandFailed || sawTransferSettled {
		t.Fatalf("unexpected trace events: %+v", recorder.recorded())
	}
}

func TestGetResultReportsNameAdjustmentsWithoutChangingSuccessExit(t *testing.T) {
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
	runtime, err := app.newCommandRuntime(commandGet, testExactTraceOptions(filepath.Join(t.TempDir(), "get.ndjson")))
	if err != nil {
		t.Fatal(err)
	}
	settlement, err := transfer.NewDirectTreeSettlement(transfer.DirectTreeSettlementSuccess)
	if err != nil {
		t.Fatal(err)
	}
	receiveID, jobID := newGetReportingIDs(t)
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
		Destination: filepath.Join(t.TempDir(), "project"),
		NameAdjustments: engine.NameAdjustmentSummary{
			Count: 1,
			Samples: []engine.NameAdjustment{
				{LogicalPath: "sub/CON.txt", PhysicalPath: "sub/entry-CON.windshare-01.txt"},
			},
		},
		Operation: receiveID,
		Job:       jobID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if code := app.reportEngineReceive(settled, receiveReportContext{}, runtime, nil); code != ExitOK {
		t.Fatalf("exit=%d, want %d", code, ExitOK)
	}
	runtime.Close()
	output := stderr.String()
	for _, want := range []string{
		"Download completed",
		"1 item saved under a compatible name:",
		"sub/CON.txt -> sub/entry-CON.windshare-01.txt",
	} {
		if !strings.Contains(output, want) {
			t.Fatalf("stderr=%q missing %q", output, want)
		}
	}
	var settledPayload struct {
		NameAdjustments string `json:"name_adjustments"`
	}
	foundSettled := false
	for _, rec := range recorder.recorded() {
		if rec.Event == "transfer_settled" {
			foundSettled = true
			decodeRecordPayload(t, rec.Payload, &settledPayload)
		}
	}
	if !foundSettled || settledPayload.NameAdjustments != "1" {
		t.Fatalf("transfer_settled name_adjustments = %q (found=%t)", settledPayload.NameAdjustments, foundSettled)
	}
}

func testFileSettlementFixtures(t *testing.T) (paused, failed, collision, ownershipBlocked, revisionConflict transfer.FileSettlement) {
	t.Helper()
	var share catalog.ShareInstance
	var fileID catalog.FileID
	var revision content.FileRevision
	var session transfer.OutputSessionID
	var object transfer.OwnedObjectID
	share[0], fileID[0], revision[0], session[0], object[0] = 1, 2, 3, 4, 5
	geometry, err := content.NewFileGeometry(uint64(catalog.MinChunkSize), catalog.MinChunkSize)
	if err != nil {
		t.Fatal(err)
	}
	descriptor, err := content.NewFileRevisionDescriptor(share, fileID, revision, geometry, catalog.ModifiedTime{})
	if err != nil {
		t.Fatal(err)
	}
	locator, err := transfer.NewPathMaterializationLocator("dir/file.bin")
	if err != nil {
		t.Fatal(err)
	}
	binding, err := transfer.NewMaterializedFileBinding(session, descriptor, locator, object)
	if err != nil {
		t.Fatal(err)
	}
	checkpoint, err := transfer.VerifyRestartRanges(binding, 1, content.RangeSet{})
	if err != nil {
		t.Fatal(err)
	}
	paused, err = transfer.NewVerifiedFileSettlement(transfer.FilePaused, checkpoint)
	if err != nil {
		t.Fatal(err)
	}
	failed, err = transfer.NewFailedFileSettlement(binding)
	if err != nil {
		t.Fatal(err)
	}
	collision, err = transfer.NewTransactionCollisionFileSettlement(binding)
	if err != nil {
		t.Fatal(err)
	}
	ref, err := transfer.NewMaterializationStateRef(binding.OutputSessionID(), binding.Locator().Digest())
	if err != nil {
		t.Fatal(err)
	}
	ownershipBlocked, err = transfer.NewTransactionItemBlockedFileSettlement(binding, ref, transfer.ItemBlockOwnershipUnknown)
	if err != nil {
		t.Fatal(err)
	}
	revisionConflict, err = transfer.NewTransactionItemBlockedFileSettlement(binding, ref, transfer.ItemBlockRevisionConflict)
	if err != nil {
		t.Fatal(err)
	}
	return paused, failed, collision, ownershipBlocked, revisionConflict
}

func TestReceiveItemFailureLabels(t *testing.T) {
	fileTests := []struct {
		name string
		item engine.ReceiveFileFailure
		want string
	}{
		{name: "interrupted", item: engine.ReceiveFileFailure{Kind: engine.ReceiveFileFailureInterrupted}, want: "interrupted"},
		{name: "timed out", item: engine.ReceiveFileFailure{Kind: engine.ReceiveFileFailureTimedOut}, want: "timed out"},
		{name: "output", item: engine.ReceiveFileFailure{Kind: engine.ReceiveFileFailureOutput}, want: outputFailureFileReason},
		{name: "source changed", item: engine.ReceiveFileFailure{Kind: engine.ReceiveFileFailureSourceChanged}, want: changedSourceLabel},
		{name: "source unavailable", item: engine.ReceiveFileFailure{Kind: engine.ReceiveFileFailureSourceUnavailable}, want: sourceUnavailableFileReason},
		{name: "share stopped", item: engine.ReceiveFileFailure{Kind: engine.ReceiveFileFailureShareStopped}, want: shareStoppedFileReason},
		{name: "transfer", item: engine.ReceiveFileFailure{Kind: engine.ReceiveFileFailureTransfer}, want: transferFailureFileReason},
		{name: "collision", item: engine.ReceiveFileFailure{Kind: engine.ReceiveFileFailureCollision}, want: "destination collision"},
		{name: "ownership item block", item: engine.ReceiveFileFailure{Kind: engine.ReceiveFileFailureItemBlocked, ItemBlock: transfer.ItemBlockOwnershipUnknown}, want: "staged data could not be verified for resume"},
		{name: "owned object item block", item: engine.ReceiveFileFailure{Kind: engine.ReceiveFileFailureItemBlocked, ItemBlock: transfer.ItemBlockOwnedObjectUnknown}, want: "staged data could not be verified for resume"},
		{name: "diagnostic item block", item: engine.ReceiveFileFailure{Kind: engine.ReceiveFileFailureItemBlocked, ItemBlock: transfer.ItemBlockRevisionConflict}, want: transfer.ItemBlockRevisionConflict.DiagnosticName()},
		{name: "invalid item block falls back to neutral failed", item: engine.ReceiveFileFailure{Kind: engine.ReceiveFileFailureItemBlocked}, want: unknownFileFailureReason},
		{name: "unknown falls back to neutral failed", item: engine.ReceiveFileFailure{Kind: engine.ReceiveFileFailureUnknown}, want: unknownFileFailureReason},
		{name: "zero falls back to neutral failed", item: engine.ReceiveFileFailure{}, want: unknownFileFailureReason},
	}
	for _, test := range fileTests {
		t.Run("file/"+test.name, func(t *testing.T) {
			if got := receiveFileFailureLabel(test.item); got != test.want {
				t.Fatalf("receiveFileFailureLabel(%+v) = %q, want %q", test.item, got, test.want)
			}
		})
	}

	dirTests := []struct {
		name string
		item engine.ReceiveDirectoryFailure
		want string
	}{
		{name: "source changed", item: engine.ReceiveDirectoryFailure{Kind: engine.ReceiveDirectoryFailureSourceChanged}, want: changedSourceLabel},
		{name: "output", item: engine.ReceiveDirectoryFailure{Kind: engine.ReceiveDirectoryFailureOutput}, want: outputFailureFileReason},
		{name: "unavailable", item: engine.ReceiveDirectoryFailure{Kind: engine.ReceiveDirectoryFailureUnavailable}, want: directoryUnavailableReason},
		{name: "zero fallback", item: engine.ReceiveDirectoryFailure{}, want: directoryUnavailableReason},
	}
	for _, test := range dirTests {
		t.Run("dir/"+test.name, func(t *testing.T) {
			if got := receiveDirectoryFailureLabel(test.item); got != test.want {
				t.Fatalf("receiveDirectoryFailureLabel(%+v) = %q, want %q", test.item, got, test.want)
			}
		})
	}
}

func TestReceivePausePromptAlignsHeadlineAndItemLabels(t *testing.T) {
	startedJob := transfer.JobResult{
		Progress: transfer.ReceiveProgressSnapshot{
			Resume:        transfer.ResumeProgress{Known: true},
			Discovery:     transfer.DiscoveryComplete,
			CountersExact: true,
		},
	}
	tests := []struct {
		name         string
		pause        engine.ReceivePause
		wantPresent  []string
		wantExcluded []string
	}{
		{
			name: "wait timeout aligns headline and file line without output blame",
			pause: engine.ReceivePause{
				Recovery: engine.ReceiveRecoveryOutcome{Retention: engine.ReceiveRetentionCheckpoints, Reason: engine.ReceiveRecoveryTransferFailure},
				Failure:  engine.Failure{Code: engine.FailureDeadline},
				Actions:  []engine.ReceiveRecoveryAction{engine.ReceiveRecoveryRetry, engine.ReceiveRecoveryDiscard, engine.ReceiveRecoveryExit},
				ItemFailures: engine.ReceiveItemFailures{
					Files: []engine.ReceiveFileFailure{{Path: "payload.bin", Kind: engine.ReceiveFileFailureTimedOut}},
				},
				Transfer: startedJob,
			},
			wantPresent:  []string{"Download paused: The operation timed out. Saved partials: 0 B.", `"payload.bin": timed out`},
			wantExcluded: []string{"transfer or output failure", outputFailureFileReason, "..", ">="},
		},
		{
			name: "relay access denied aligns headline and transfer file line",
			pause: engine.ReceivePause{
				Recovery: engine.ReceiveRecoveryOutcome{Retention: engine.ReceiveRetentionCheckpoints, Reason: engine.ReceiveRecoveryTransferFailure},
				Failure:  engine.Failure{Code: engine.FailureRelayAccessDenied},
				Actions:  []engine.ReceiveRecoveryAction{engine.ReceiveRecoveryRetry, engine.ReceiveRecoveryDiscard, engine.ReceiveRecoveryExit},
				ItemFailures: engine.ReceiveItemFailures{
					Files: []engine.ReceiveFileFailure{{Path: "payload.bin", Kind: engine.ReceiveFileFailureTransfer}},
				},
				Transfer: startedJob,
			},
			wantPresent:  []string{"Download paused: Relay access was denied. Saved partials: 0 B.", `"payload.bin": transfer failure`},
			wantExcluded: []string{"transfer or output failure", outputFailureFileReason, "..", ">="},
		},
		{
			name: "local output failure aligns headline with file and directory output lines",
			pause: engine.ReceivePause{
				Recovery: engine.ReceiveRecoveryOutcome{Retention: engine.ReceiveRetentionCheckpoints, Reason: engine.ReceiveRecoveryTransferFailure},
				Failure:  engine.Failure{Code: engine.FailureOutputFailed},
				Actions:  []engine.ReceiveRecoveryAction{engine.ReceiveRecoveryRetry, engine.ReceiveRecoveryDiscard, engine.ReceiveRecoveryExit},
				ItemFailures: engine.ReceiveItemFailures{
					Files:       []engine.ReceiveFileFailure{{Path: "payload.bin", Kind: engine.ReceiveFileFailureOutput}},
					Directories: []engine.ReceiveDirectoryFailure{{Path: "sub", Kind: engine.ReceiveDirectoryFailureOutput}},
				},
				Transfer: startedJob,
			},
			wantPresent:  []string{"Download paused: The destination could not be updated safely. Saved partials: 0 B.", `"payload.bin": output failure`, `"sub": output failure`},
			wantExcluded: []string{"transfer or output failure", directoryUnavailableReason, "..", ">="},
		},
		{
			name: "zero failure uses neutral pause headline",
			pause: engine.ReceivePause{
				Recovery: engine.ReceiveRecoveryOutcome{Retention: engine.ReceiveRetentionCheckpoints, Reason: engine.ReceiveRecoveryTransferFailure},
				Actions:  []engine.ReceiveRecoveryAction{engine.ReceiveRecoveryExit},
				Transfer: startedJob,
			},
			wantPresent:  []string{"Download paused: the transfer could not finish. Saved partials: 0 B."},
			wantExcluded: []string{"transfer or output failure", "..", ">="},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			app, stderr := newSourceDriftReportingApp(t)
			if _, err := app.promptReceiveRecovery(t.Context(), bufio.NewReader(strings.NewReader("e\n")), test.pause); err != nil {
				t.Fatal(err)
			}
			assertContainsAndExcludes(t, stderr.String(), test.wantPresent, test.wantExcluded)
		})
	}
}

func TestGetResultReportsInterruptedFileReasonMatchingSummary(t *testing.T) {
	paused, _, _, _, _ := testFileSettlementFixtures(t)
	tests := []struct {
		name         string
		interruption transfer.TransferInterruption
		cause        error
		wantFileLine string
		wantReason   string
	}{
		{
			name:         "canceled",
			interruption: transfer.TransferInterruptionCanceled,
			cause:        context.Canceled,
			wantFileLine: `"dir/file.bin": interrupted`,
			wantReason:   "The operation was interrupted.",
		},
		{
			name:         "deadline",
			interruption: transfer.TransferInterruptionDeadline,
			cause:        context.DeadlineExceeded,
			wantFileLine: `"dir/file.bin": timed out`,
			wantReason:   "The operation timed out.",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			stderr := &bytes.Buffer{}
			app := &App{
				Stderr: stderr,
				terminalCapabilities: terminalcanvas.CapabilityProviderFunc(func() terminalcanvas.Capabilities {
					return terminalcanvas.Capabilities{Columns: 500}
				}),
			}
			runtime, err := app.newCommandRuntime(commandGet, observationOptions{})
			if err != nil {
				t.Fatal(err)
			}
			job := transfer.JobResult{
				Outcome:                 transfer.DirectTreeOutcomePaused,
				TerminationCause:        test.cause,
				TerminationInterruption: test.interruption,
				Files: []transfer.FileJobFailure{{
					Path:         "dir/file.bin",
					Stage:        transfer.FailureBlockTransfer,
					Cause:        test.cause,
					Interruption: test.interruption,
					Settlement:   paused,
				}},
				Progress: transfer.ReceiveProgressSnapshot{
					Discovery:       transfer.DiscoveryComplete,
					CountersExact:   true,
					DiscoveredFiles: 1,
					FileOutcomes:    transfer.FileOutcomeSummary{PausedFiles: 1},
				},
			}
			code := app.reportTransferResultWithAdmission(
				t, t.Context(), job, nil, nil, nil,
				t.TempDir(), false, runtime.Clock().Now(), runtime,
			)
			runtime.Close()
			output := stderr.String()
			if code != ExitFailure {
				t.Fatalf("exit=%d, want %d; stderr=%q", code, ExitFailure, output)
			}
			for _, want := range []string{"Download paused", test.wantFileLine, test.wantReason} {
				if !strings.Contains(output, want) {
					t.Fatalf("stderr=%q missing %q", output, want)
				}
			}
			if strings.Contains(output, "transfer or output failure") || strings.Contains(output, `"dir/file.bin": `+unknownFileFailureReason) {
				t.Fatalf("stderr=%q unexpectedly mislabeled interrupted file", output)
			}
		})
	}
}

func testPeerStoppedError(t *testing.T) error {
	t.Helper()
	body, err := protocolsession.EncodeSessionTerminal(protocolsession.SessionTerminal{
		Code:    session.SessionStoppedCode,
		Message: "Sender stopped",
	})
	if err != nil {
		t.Fatal(err)
	}
	message, err := protocolsession.NewMessage(protocolsession.MessageSessionTerminal, nil, body)
	if err != nil {
		t.Fatal(err)
	}
	return protocolsession.NewPeerSessionTerminalError(message)
}

// A stopped share ends every in-flight file through the transport, so the file
// lines must agree with the "This share has stopped" result instead of
// blaming the transfer or the destination.
func TestStoppedShareFileReasonMatchesSummary(t *testing.T) {
	paused, _, _, _, _ := testFileSettlementFixtures(t)
	transport, err := transferfault.NewSession(transferfault.ScopeSessionTerminal, transferfault.SessionTransport)
	if err != nil {
		t.Fatal(err)
	}
	job := transfer.JobResult{
		Outcome:          transfer.DirectTreeOutcomePaused,
		TerminationFault: transport,
		Files: []transfer.FileJobFailure{{
			Path: "dir/file.bin", Stage: transfer.FailureBlockTransfer, Fault: transport, Settlement: paused,
		}},
		Progress: transfer.ReceiveProgressSnapshot{
			Discovery: transfer.DiscoveryComplete, CountersExact: true, DiscoveredFiles: 1,
			FileOutcomes: transfer.FileOutcomeSummary{PausedFiles: 1},
		},
	}
	const fileLine = `"dir/file.bin": share stopped`
	excluded := []string{"transfer or output failure", outputFailureFileReason, transferFailureFileReason}

	for _, tc := range []struct {
		name      string
		retention engine.ReceiveProgressRetention
	}{
		{"auto-retired", engine.ReceiveRetentionDiscarded},
		{"retained fallback", engine.ReceiveRetentionCheckpoints},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app, stderr := newSourceDriftReportingApp(t)
			runtime, err := app.newCommandRuntime(commandGet, observationOptions{})
			if err != nil {
				t.Fatal(err)
			}
			operation, jobID := newGetReportingIDs(t)
			settled, err := engine.SettleReceive(engine.ReceiveSettlementInput{
				Result:       job,
				RuntimeError: testPeerStoppedError(t),
				Destination:  t.TempDir(),
				Operation:    operation,
				Job:          jobID,
			})
			if err != nil {
				t.Fatal(err)
			}
			settled.Value.Recovery.Retention = tc.retention
			code := app.reportEngineReceive(settled, receiveReportContext{}, runtime, nil)
			runtime.Close()
			if code != ExitNetwork {
				t.Fatalf("exit=%d want=%d stderr=%q", code, ExitNetwork, stderr.String())
			}
			assertContainsAndExcludes(t, stderr.String(), []string{
				fileLine,
				"Download stopped",
				"Reason: This share has stopped.",
			}, excluded)
		})
	}
}

// The stop verdict is task-wide but the label is per file: a local output
// fault on one file must stay visible beside the files the stop interrupted.
func TestStoppedShareKeepsLocalFaultLabelBesideStoppedFiles(t *testing.T) {
	paused, _, _, _, _ := testFileSettlementFixtures(t)
	transport, err := transferfault.NewSession(transferfault.ScopeSessionTerminal, transferfault.SessionTransport)
	if err != nil {
		t.Fatal(err)
	}
	local, err := transferfault.NewOutput(transferfault.ScopeFileLocal, transferfault.OutputStateIO)
	if err != nil {
		t.Fatal(err)
	}
	operation, jobID := newGetReportingIDs(t)
	settled, err := engine.SettleReceive(engine.ReceiveSettlementInput{
		Result: transfer.JobResult{
			Outcome:          transfer.DirectTreeOutcomePaused,
			TerminationFault: transport,
			Files: []transfer.FileJobFailure{
				{Path: "a.bin", Stage: transfer.FailureBlockTransfer, Fault: transport, Settlement: paused},
				{Path: "b.bin", Stage: transfer.FailureFileOutput, Fault: local, Settlement: paused},
			},
		},
		RuntimeError: testPeerStoppedError(t),
		Destination:  t.TempDir(),
		Operation:    operation,
		Job:          jobID,
	})
	if err != nil {
		t.Fatal(err)
	}
	settled.Value.Recovery.Retention = engine.ReceiveRetentionDiscarded
	app, stderr := newSourceDriftReportingApp(t)
	runtime, err := app.newCommandRuntime(commandGet, observationOptions{})
	if err != nil {
		t.Fatal(err)
	}
	code := app.reportEngineReceive(settled, receiveReportContext{}, runtime, nil)
	runtime.Close()
	if code != ExitNetwork {
		t.Fatalf("exit=%d want=%d stderr=%q", code, ExitNetwork, stderr.String())
	}
	out := stderr.String()
	assertContainsAndExcludes(t, out, []string{
		`"a.bin": share stopped`,
		`"b.bin": ` + outputFailureFileReason,
	}, []string{`"b.bin": share stopped`, "transfer or output failure"})
}

func TestNeedsAttentionPreparationReportsBlockingOperationID(t *testing.T) {
	var blocking receivecontract.OperationID
	blocking[0] = 0xab
	blocking[1] = 0xcd
	outDir := t.TempDir()
	app, stderr := newSourceDriftReportingApp(t)
	runtime, err := app.newCommandRuntime(commandGet, observationOptions{})
	if err != nil {
		t.Fatal(err)
	}
	code := app.reportEngineReceive(engine.TaskCompletion[engine.ReceiveResult]{
		Outcome:      engine.OutcomeFailed,
		FailureClass: engine.FailureLocal,
		Err:          errors.New("existing operation needs attention"),
		Value: engine.ReceiveResult{
			BlockingOperation: blocking,
			Destination:       outDir,
			Recovery: engine.ReceiveRecoveryOutcome{
				Retention: engine.ReceiveRetentionNone,
				Reason:    engine.ReceiveRecoveryOutputAttention,
			},
		},
	}, receiveReportContext{outputDirectory: outDir}, runtime, nil)
	runtime.Close()
	if code != ExitFailure {
		t.Fatalf("exit=%d want=%d stderr=%q", code, ExitFailure, stderr.String())
	}
	assertContainsAndExcludes(t, stderr.String(), []string{
		"Inspect the reported failure before retrying.",
		fmt.Sprintf("Look for operation ID %x in: wind resume list", blocking.Bytes()),
	}, nil)
}
