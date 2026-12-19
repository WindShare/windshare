package humanoutput

import (
	"strings"
	"testing"
	"time"

	"github.com/windshare/windshare/cmd/wind/internal/terminalcanvas"
	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/engine"
)

func TestTransferResultVocabularyAndOutcomeAuthority(t *testing.T) {
	t.Parallel()
	driftFailure := &engine.Failure{Code: engine.FailureSourceChanged}
	tests := []struct {
		name      string
		status    ResultStatus
		drift     bool
		failure   *engine.Failure
		headline  string
		completed bool
	}{
		{"success", ResultSuccess, false, nil, "Download completed", true},
		{"partial", ResultPartial, false, &engine.Failure{Code: engine.FailureOutputFailed}, "finished partially", false},
		{"paused", ResultPaused, false, &engine.Failure{Code: engine.FailureOutputBusy}, "Download paused", false},
		{"failed", ResultFailed, false, &engine.Failure{Code: engine.FailureRelayUnavailable}, "Download failed", false},
		{"paused drift", ResultPaused, true, driftFailure, "Download paused", false},
		{"drift", ResultFailed, true, driftFailure, "source changed", false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			result := TransferResult{
				Status: test.status, SourceDrift: test.drift,
				Elapsed:     9*time.Second + 600*time.Millisecond,
				Destination: "out\n\x1b[31m", DestinationAdjusted: true,
				Files: transfer.FileOutcomeSummary{
					DownloadedFiles: 3, ResumedFiles: 2, PausedFiles: 1,
					CollisionFiles: 1, ItemBlockedFiles: 2, FailedFiles: 1,
					ModifiedTimeWarnings: 1,
				},
				DirectoryFailures: 1, OmittedDiagnostics: 2,
				PublishedBytes: 5_000_000, CountersExact: false, Failure: test.failure,
			}
			var text strings.Builder
			for _, line := range formatTransferResult(result, SelectSymbols(false)) {
				text.WriteString(lineText(line))
				text.WriteByte('\n')
			}
			output := text.String()
			if strings.Contains(output, " · ") || !strings.Contains(output, " | ") {
				t.Errorf("ASCII result separators did not fall back: %q", output)
			}
			if !strings.Contains(output, test.headline) {
				t.Errorf("output %q missing %q", output, test.headline)
			}
			if strings.Contains(output, "Download completed") != test.completed {
				t.Errorf("completed vocabulary mismatch: %q", output)
			}
			if test.drift && !strings.Contains(output, "source changed") {
				t.Errorf("drift reason missing from %q", output)
			}
			for _, want := range []string{
				`Destination: out\n\x1b[31m`, "adjusted", "3 downloaded", "2 resumed", "1 paused",
				"1 collision", "2 item-blocked", "1 failed", "1 modified-time warning",
				"1 directory failed", "2 diagnostics omitted", ">=4.7 MB",
			} {
				if !strings.Contains(output, want) {
					t.Errorf("output %q missing %q", output, want)
				}
			}
		})
	}

	for _, test := range []struct {
		name      string
		drift     bool
		wantDrift bool
	}{
		{"stopped", false, false},
		{"stopped drift", true, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			var text strings.Builder
			for _, line := range formatTransferResult(TransferResult{
				Status: ResultStopped, SourceDrift: test.drift, Elapsed: time.Second, Destination: "out",
				Files: transfer.FileOutcomeSummary{PausedFiles: 1}, CountersExact: true,
			}, SelectSymbols(false)) {
				text.WriteString(lineText(line))
				text.WriteByte('\n')
			}
			output := text.String()
			if !strings.Contains(output, "Download stopped") || !strings.Contains(output, "1 unfinished") ||
				strings.Contains(output, "because the source changed") != test.wantDrift {
				t.Fatalf("stopped output = %q, wantDrift=%t", output, test.wantDrift)
			}
		})
	}
}

func TestShareResultNeverInfersTrafficTotals(t *testing.T) {
	t.Parallel()
	clean := ShareResult{Published: true, StoppedCleanly: true, Elapsed: time.Hour}
	lines := formatShareResult(clean, SelectSymbols(true))
	if len(lines) != 1 {
		t.Fatalf("clean share lines = %d, want 1", len(lines))
	}
	text := lineText(lines[0])
	if text != "✔ Sharing stopped" || strings.ContainsAny(text, "0123456789") {
		t.Fatalf("clean share result = %q", text)
	}

	failed := ShareResult{
		Published: true,
		Failure:   &engine.Failure{Code: engine.FailureRelayUnavailable},
	}
	failedLines := formatShareResult(failed, SelectSymbols(false))
	if len(failedLines) != 1 || !strings.Contains(lineText(failedLines[0]), "Sharing failed") {
		t.Fatalf("failed share result = %v", failedLines)
	}
}

func TestSecondaryCleanupFailureFollowsPrimaryFailure(t *testing.T) {
	t.Parallel()
	renderLines := func(lines []terminalcanvas.Line) string {
		var out strings.Builder
		for _, line := range lines {
			out.WriteString(lineText(line))
			out.WriteByte('\n')
		}
		return out.String()
	}

	cleanup := &engine.Failure{Code: engine.FailureDeadline}
	primary := &engine.Failure{Code: engine.FailureRelayAccessDenied}

	transferOut := renderLines(formatTransferResult(TransferResult{
		Status: ResultFailed, Elapsed: time.Second, Destination: "out",
		CountersExact: true, Failure: primary, CleanupFailure: cleanup,
	}, SelectSymbols(false)))
	reasonIdx := strings.Index(transferOut, "Reason:")
	cleanupIdx := strings.Index(transferOut, "Cleanup also failed: The operation timed out.")
	if reasonIdx < 0 || cleanupIdx < 0 || reasonIdx >= cleanupIdx {
		t.Fatalf("transfer cleanup must follow Reason: %q", transferOut)
	}

	successCleanupLines := formatTransferResult(TransferResult{
		Status: ResultSuccess, Elapsed: time.Second, Destination: "out",
		CountersExact: true, CleanupFailure: cleanup,
	}, SelectSymbols(false))
	successCleanupOut := renderLines(successCleanupLines)
	if !strings.Contains(successCleanupOut, "Download completed") ||
		!strings.Contains(successCleanupOut, "Cleanup warning: The operation timed out.") ||
		strings.Contains(successCleanupOut, "Cleanup also failed:") ||
		strings.Contains(successCleanupOut, "Reason:") {
		t.Fatalf("success transfer cleanup output = %q", successCleanupOut)
	}
	if last := successCleanupLines[len(successCleanupLines)-1]; len(last.Spans()) == 0 || last.Spans()[0].Style != terminalcanvas.StyleWarning {
		t.Fatalf("success cleanup label style = %+v, want warning", last.Spans())
	}

	shareOut := renderLines(formatShareResult(ShareResult{
		Published: true, Failure: primary, CleanupFailure: cleanup,
	}, SelectSymbols(false)))
	sharePrimaryIdx := strings.Index(shareOut, "Sharing failed:")
	shareCleanupIdx := strings.Index(shareOut, "Cleanup also failed: The operation timed out.")
	if sharePrimaryIdx < 0 || shareCleanupIdx < 0 || sharePrimaryIdx >= shareCleanupIdx {
		t.Fatalf("share cleanup must follow Sharing failed: %q", shareOut)
	}

	cleanShareOut := renderLines(formatShareResult(ShareResult{
		Published: true, StoppedCleanly: true, CleanupFailure: cleanup,
	}, SelectSymbols(false)))
	if strings.Contains(cleanShareOut, "Cleanup also failed:") {
		t.Fatalf("clean share rendered secondary cleanup: %q", cleanShareOut)
	}

	cmdOut := renderLines(formatCommandFailure(CommandFailure{
		Command: CommandGet, Failure: *primary, CleanupFailure: cleanup,
	}, SelectSymbols(false)))
	cmdPrimaryIdx := strings.Index(cmdOut, "Error:")
	cmdCleanupIdx := strings.Index(cmdOut, "Cleanup also failed: The operation timed out.")
	if cmdPrimaryIdx < 0 || cmdCleanupIdx < 0 || cmdPrimaryIdx >= cmdCleanupIdx {
		t.Fatalf("command cleanup must follow Error: %q", cmdOut)
	}

	// Explicit CleanupScope routes Runtime vs Output copy across success warnings,
	// sole-cause output cleanup failures, and secondary failure lines.
	for _, code := range []engine.FailureCode{engine.FailureOutputFailed, engine.FailureOutputBusy, engine.FailureUnexpected} {
		runtimeSuccess := renderLines(formatTransferResult(TransferResult{
			Status: ResultSuccess, Elapsed: time.Second, Destination: "out", CountersExact: true,
			CleanupFailure: &engine.Failure{Code: code}, CleanupScope: engine.ReceiveCleanupRuntime,
		}, SelectSymbols(false)))
		if !strings.Contains(runtimeSuccess, "Download completed") ||
			!strings.Contains(runtimeSuccess, "Cleanup warning: Could not finish closing transfer resources cleanly.") ||
			strings.Contains(runtimeSuccess, "could not be updated safely") ||
			strings.Contains(runtimeSuccess, "destination is busy") ||
			strings.Contains(runtimeSuccess, "before retrying") ||
			strings.Contains(runtimeSuccess, "Reason:") {
			t.Fatalf("runtime success cleanup(%v) = %q", code, runtimeSuccess)
		}
	}

	soleOutputCleanup := renderLines(formatTransferResult(TransferResult{
		Status: ResultFailed, Elapsed: time.Second, Destination: "out", CountersExact: true,
		CleanupFailure: &engine.Failure{Code: engine.FailureOutputBusy}, CleanupScope: engine.ReceiveCleanupOutput,
	}, SelectSymbols(false)))
	if !strings.Contains(soleOutputCleanup, "Download failed") ||
		!strings.Contains(soleOutputCleanup, "Reason: Some temporary files are still in use. Close any program holding them open before cleaning up.") ||
		strings.Contains(soleOutputCleanup, "Cleanup also failed:") ||
		strings.Contains(soleOutputCleanup, "Cleanup warning:") ||
		strings.Contains(soleOutputCleanup, "before retrying") {
		t.Fatalf("sole output cleanup failure = %q", soleOutputCleanup)
	}

	scopedCmdOut := renderLines(formatCommandFailure(CommandFailure{
		Command: CommandGet, Failure: *primary, CleanupFailure: cleanup, CleanupScope: engine.ReceiveCleanupOutput,
	}, SelectSymbols(false)))
	if !strings.Contains(scopedCmdOut, "Cleanup also failed: Cleaning up temporary files timed out.") {
		t.Fatalf("scoped output command cleanup = %q", scopedCmdOut)
	}
	runtimeCmdOut := renderLines(formatCommandFailure(CommandFailure{
		Command: CommandGet, Failure: *primary, CleanupFailure: cleanup, CleanupScope: engine.ReceiveCleanupRuntime,
	}, SelectSymbols(false)))
	if !strings.Contains(runtimeCmdOut, "Cleanup also failed: Could not finish closing transfer resources cleanly.") {
		t.Fatalf("scoped runtime command cleanup = %q", runtimeCmdOut)
	}
}

func TestTransferResultPreservesPublishedDestinationKind(t *testing.T) {
	t.Parallel()
	for _, destination := range []string{"./archive.zip", "./vacation_photos/"} {
		result := TransferResult{Status: ResultSuccess, Destination: destination, CountersExact: true}
		lines := formatTransferResult(result, SelectSymbols(false))
		if got := lineText(lines[1]); !strings.Contains(got, destination) {
			t.Errorf("destination line = %q, want %q", got, destination)
		}
	}
}

func TestTransferResultExplainsLocalOutcomeWithoutSourceOrUnexpectedWording(t *testing.T) {
	tests := []struct {
		code     engine.FailureCode
		outcomes transfer.FileOutcomeSummary
		want     string
	}{
		{engine.FailureCheckpointRevisionConflict, transfer.FileOutcomeSummary{ItemBlockedFiles: 1, RevisionConflictFiles: 1}, "another source revision"},
		{engine.FailureCheckpointInvalid, transfer.FileOutcomeSummary{ItemBlockedFiles: 1, CheckpointInvalidFiles: 1}, "invalid checkpoint binding"},
		{engine.FailureOwnedObjectUnknown, transfer.FileOutcomeSummary{ItemBlockedFiles: 1, OwnedObjectUnknownFiles: 1}, "destination object it owns"},
		{engine.FailureDestinationCollision, transfer.FileOutcomeSummary{CollisionFiles: 1}, "Existing destinations prevented"},
	}
	for _, test := range tests {
		failure := engine.Failure{Code: test.code}
		result := TransferResult{
			Status: ResultPartial, Destination: "out", Files: test.outcomes,
			CountersExact: true, Failure: &failure,
		}
		var output strings.Builder
		for _, line := range formatTransferResult(result, SelectSymbols(false)) {
			output.WriteString(lineText(line))
		}
		text := output.String()
		if !strings.Contains(text, test.want) || strings.Contains(text, "unexpected") ||
			strings.Contains(text, "source content changed") || strings.Contains(text, "needs attention") {
			t.Fatalf("local outcome output = %q", text)
		}
	}
}

func TestDisplayValuesAreEscapedBeforeLayout(t *testing.T) {
	t.Parallel()
	subject := SharingSubject{Kind: SharingFile, Name: "bad\n\x1b\u202efile", FileBytes: 1}
	text := lineText(formatSharingSubject(subject, SelectSymbols(false)))
	if strings.ContainsAny(text, "\n\r\x1b") || !strings.Contains(text, `bad\n\x1b\u202efile`) {
		t.Fatalf("escaped subject = %q", text)
	}
}

func TestTransferResultFormatsNameAdjustmentsOnlyWhenPresent(t *testing.T) {
	t.Parallel()
	render := func(res TransferResult) string {
		var out strings.Builder
		for _, line := range formatTransferResult(res, SelectSymbols(false)) {
			out.WriteString(lineText(line))
			out.WriteByte('\n')
		}
		return out.String()
	}

	plain := render(TransferResult{Status: ResultSuccess, Destination: "out", CountersExact: true})
	if strings.Contains(plain, "compatible name") {
		t.Fatalf("zero adjustments emitted notice: %q", plain)
	}

	single := render(TransferResult{
		Status: ResultSuccess, Destination: "out", CountersExact: false,
		NameAdjustments: engine.NameAdjustmentSummary{
			Count: 1,
			Samples: []engine.NameAdjustment{
				{LogicalPath: "sub/CON\x1b[31m.txt", PhysicalPath: "sub/entry-CON.windshare-01.txt"},
			},
		},
	})
	for _, want := range []string{
		"1 item saved under a compatible name:",
		`sub/CON\x1b[31m.txt -> sub/entry-CON.windshare-01.txt`,
	} {
		if !strings.Contains(single, want) {
			t.Fatalf("single adjustment output %q missing %q", single, want)
		}
	}
	if strings.Contains(single, ">=1 item") || strings.Contains(single, "more;") {
		t.Fatalf("unexpected inexact or overflow wording: %q", single)
	}

	capped := render(TransferResult{
		Status: ResultSuccess, Destination: "out", CountersExact: true,
		NameAdjustments: engine.NameAdjustmentSummary{
			Count: 25,
			Samples: []engine.NameAdjustment{
				{LogicalPath: "a:1.txt", PhysicalPath: "a-1.windshare-01.txt"},
				{LogicalPath: "a:2.txt", PhysicalPath: "a-2.windshare-02.txt"},
			},
		},
	})
	for _, want := range []string{
		"25 items saved under compatible names:",
		"a:1.txt -> a-1.windshare-01.txt",
		"23 more; --trace logs mappings applied during a run.",
	} {
		if !strings.Contains(capped, want) {
			t.Fatalf("capped adjustment output %q missing %q", capped, want)
		}
	}
}

func TestFormatRetainedProgressMatchesSummaryUnits(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		progress transfer.ReceiveProgressSnapshot
		want     string
		wantOK   bool
	}{
		{
			name:     "uninitialized zero snapshot is omitted instead of printing >=0",
			progress: transfer.ReceiveProgressSnapshot{},
			want:     "",
			wantOK:   false,
		},
		{
			name:     "invalid discovery status is omitted",
			progress: transfer.ReceiveProgressSnapshot{Discovery: transfer.DiscoveryStatus(99), CountersExact: true},
			want:     "",
			wantOK:   false,
		},
		{
			name:     "first pause with nothing saved omits previously delivered clause",
			progress: transfer.ReceiveProgressSnapshot{Discovery: transfer.DiscoveryOpen, CountersExact: true, Resume: transfer.ResumeProgress{Known: true}},
			want:     "Saved partials: 0 B.",
			wantOK:   true,
		},
		{
			name: "first pause with saved partials omits previously delivered clause",
			progress: transfer.ReceiveProgressSnapshot{
				Discovery: transfer.DiscoveryComplete, RestartReusableBytes: 679_477_248, CountersExact: true,
			},
			want:   "Saved partials: 648.0 MB.",
			wantOK: true,
		},
		{
			name: "exact saved partials truncate downward instead of rounding up to full size",
			progress: transfer.ReceiveProgressSnapshot{
				Discovery: transfer.DiscoveryComplete, RestartReusableBytes: binaryMega - 1, CountersExact: true,
			},
			want:   "Saved partials: 1023.9 KB.",
			wantOK: true,
		},
		{
			name: "one previously delivered file is singular",
			progress: transfer.ReceiveProgressSnapshot{
				Discovery: transfer.DiscoveryComplete, RestartReusableBytes: 679_477_248, PreviouslyPublishedBytes: 2,
				FileOutcomes: transfer.FileOutcomeSummary{PreviouslyPublishedFiles: 1}, CountersExact: true,
			},
			want:   "Saved partials: 648.0 MB. Previously delivered: 1 file (2 B).",
			wantOK: true,
		},
		{
			name: "previously delivered empty file is still reported",
			progress: transfer.ReceiveProgressSnapshot{
				Discovery: transfer.DiscoveryComplete, FileOutcomes: transfer.FileOutcomeSummary{PreviouslyPublishedFiles: 1},
				PublishedFiles: 1, CountersExact: true,
			},
			want:   "Saved partials: 0 B. Previously delivered: 1 file (0 B).",
			wantOK: true,
		},
		{
			name: "large counts use digit grouping",
			progress: transfer.ReceiveProgressSnapshot{
				Discovery: transfer.DiscoveryComplete, RestartReusableBytes: 999, PreviouslyPublishedBytes: 8_900,
				FileOutcomes: transfer.FileOutcomeSummary{PreviouslyPublishedFiles: 2_002}, CountersExact: true,
			},
			want:   "Saved partials: 999 B. Previously delivered: 2,002 files (8.7 KB).",
			wantOK: true,
		},
		{
			name: "saturated counters with earlier deliveries use lower-bound prefix",
			progress: transfer.ReceiveProgressSnapshot{
				Discovery: transfer.DiscoveryComplete, RestartReusableBytes: 1_500_000_000, PreviouslyPublishedBytes: 3_000,
				FileOutcomes: transfer.FileOutcomeSummary{PreviouslyPublishedFiles: 3},
			},
			want:   "Saved partials: >=1.39 GB. Previously delivered: >=3 files (>=2.9 KB).",
			wantOK: true,
		},
		{
			name: "saturated counters without earlier deliveries omit zero previously delivered clause",
			progress: transfer.ReceiveProgressSnapshot{
				Discovery: transfer.DiscoveryFailed, RestartReusableBytes: 1_500_000_000,
			},
			want:   "Saved partials: >=1.39 GB.",
			wantOK: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			got, ok := FormatRetainedProgress(test.progress)
			if ok != test.wantOK || got != test.want {
				t.Fatalf("FormatRetainedProgress() = (%q, %t), want (%q, %t)", got, ok, test.want, test.wantOK)
			}
		})
	}
}
