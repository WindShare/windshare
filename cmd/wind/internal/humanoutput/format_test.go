package humanoutput

import (
	"math"
	"strings"
	"testing"
	"time"

	"github.com/windshare/windshare/engine"
)

func TestDurationFormattersAreDeterministic(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name string
		got  string
		want string
	}{
		{"negative elapsed", FormatElapsed(-time.Second), "0.0s"},
		{"fractional elapsed", FormatElapsed(9*time.Second + 550*time.Millisecond), "9.6s"},
		{"minute elapsed", FormatElapsed(65 * time.Second), "1m 5s"},
		{"last tenth before a minute", FormatElapsed(59*time.Second + 949*time.Millisecond), "59.9s"},
		{"rounds up to a minute", FormatElapsed(59*time.Second + 950*time.Millisecond), "1m 0s"},
		{"exactly a minute", FormatElapsed(time.Minute), "1m 0s"},
		{"rounds half a second up", FormatElapsed(65*time.Second + 500*time.Millisecond), "1m 6s"},
		{"maximum elapsed does not wrap", FormatElapsed(math.MaxInt64), "2562047h 47m"},
		{"short eta", FormatETA(2), "2s left"},
		{"minute eta", FormatETA(125), "2m 5s left"},
		{"hour eta", FormatETA(3_725), "1h 2m left"},
	} {
		if test.got != test.want {
			t.Errorf("%s = %q, want %q", test.name, test.got, test.want)
		}
	}
}

func TestFailureMessagesCoverClosedVocabulary(t *testing.T) {
	t.Parallel()
	codes := []engine.FailureCode{
		engine.FailureUnexpected, engine.FailureCanceled, engine.FailureDeadline,
		engine.FailureInvalidInput, engine.FailureNetworkUnavailable, engine.FailureCapabilityInvalid,
		engine.FailureSelectionMissing, engine.FailureSelectionCollision, engine.FailureSelectionOverlap, engine.FailurePublication,
		engine.FailureAccountStorageError, engine.FailureRelayRejected, engine.FailureRelayUnavailable,
		engine.FailureRelayNotFound, engine.FailureRelayStopped, engine.FailureRelayAccessDenied,
		engine.FailureRelayAnonymousDisallowed,
		engine.FailureRelayRouteNotFound, engine.FailureShareNotReady, engine.FailureShareStopped, engine.FailureDirectUnavailable,
		engine.FailureDirectPolicy, engine.FailureDirectBusy,
		engine.FailureSourceUnavailable, engine.FailureSourceChanged, engine.FailureSourceMissing,
		engine.FailureSourceAccessDenied, engine.FailureSourceUnsupported, engine.FailureSourceCloudPlaceholder,
		engine.FailureSourceOmitted, engine.FailureSourceInvalidName, engine.FailureSourceFilesystemRoot,
		engine.FailureCatalogUnavailable, engine.FailureSessionFailed, engine.FailureOutputFailed,
		engine.FailureOutputNoSpace, engine.FailureDestinationBinding,
		engine.FailureOutputBusy, engine.FailureOutputOperationAlreadyRunning,
		engine.FailureOutputNeedsAttention, engine.FailureRetainedOutputMissing, engine.FailureDestinationCollision,
		engine.FailureCheckpointFailed, engine.FailureCheckpointRevisionConflict, engine.FailureCheckpointInvalid,
		engine.FailureOwnedObjectUnknown,
	}
	for _, code := range codes {
		for _, pair := range []struct {
			name string
			got  string
		}{
			{"failureMessage", failureMessage(engine.Failure{Code: code})},
			{"failureReason", failureReason(engine.Failure{Code: code})},
		} {
			if pair.got == "" || strings.Contains(pair.got, "unexpected") && code != engine.FailureUnexpected {
				t.Errorf("%s(%v) = %q", pair.name, code, pair.got)
			}
		}
	}
	for _, tc := range []struct {
		name    string
		failure engine.Failure
		want    string
	}{
		{
			name:    "sub-second share not ready polling hint is omitted",
			failure: engine.Failure{Code: engine.FailureShareNotReady, RetryAfter: 250 * time.Millisecond},
			want:    "The share is not ready yet.",
		},
		{
			name:    "sub-second relay admission polling hint is omitted",
			failure: engine.Failure{Code: engine.FailureRelayUnavailable, RetryAfter: 250 * time.Millisecond},
			want:    "The relay is unavailable.",
		},
		{
			name:    "999ms stays below human cooldown threshold",
			failure: engine.Failure{Code: engine.FailureRelayUnavailable, RetryAfter: 999 * time.Millisecond},
			want:    "The relay is unavailable.",
		},
		{
			name:    "exact one-second cooldown renders",
			failure: engine.Failure{Code: engine.FailureRelayUnavailable, RetryAfter: time.Second},
			want:    "The relay is unavailable. Retry after 1s.",
		},
		{
			name:    "fractional multi-second cooldown rounds up",
			failure: engine.Failure{Code: engine.FailureRelayUnavailable, RetryAfter: 1001 * time.Millisecond},
			want:    "The relay is unavailable. Retry after 2s.",
		},
		{
			name:    "multi-second share not ready cooldown renders",
			failure: engine.Failure{Code: engine.FailureShareNotReady, RetryAfter: 5 * time.Second},
			want:    "The share is not ready yet. Retry after 5s.",
		},
		{
			name:    "relay not found keeps terminal recovery advice",
			failure: engine.Failure{Code: engine.FailureRelayNotFound},
			want:    "The share is not currently available. Retry the original link.",
		},
		{
			name:    "output no space advises freeing space without changing -o",
			failure: engine.Failure{Code: engine.FailureOutputNoSpace},
			want:    "The destination has no space left on the device. Free disk space and retry.",
		},
	} {
		if got := failureMessage(tc.failure); got != tc.want {
			t.Errorf("%s: failureMessage = %q, want %q", tc.name, got, tc.want)
		}
	}
	for _, tc := range []struct {
		name    string
		failure engine.Failure
		want    string
	}{
		{
			name:    "relay not found reason omits manual retry advice",
			failure: engine.Failure{Code: engine.FailureRelayNotFound},
			want:    "The share is not currently available.",
		},
		{
			name:    "relay unavailable reason omits retry after",
			failure: engine.Failure{Code: engine.FailureRelayUnavailable, RetryAfter: 30 * time.Second},
			want:    "The relay is unavailable.",
		},
		{
			name:    "network unavailable reason omits manual retry advice",
			failure: engine.Failure{Code: engine.FailureNetworkUnavailable},
			want:    "The WindShare network is unavailable.",
		},
		{
			name:    "output no space reason omits manual retry advice",
			failure: engine.Failure{Code: engine.FailureOutputNoSpace},
			want:    "The destination has no space left on the device.",
		},
		{
			name:    "source path survives reason formatting",
			failure: engine.Failure{Code: engine.FailureSourceUnavailable, SourcePath: "notes.txt"},
			want:    "The source content is unavailable. Path: notes.txt",
		},
	} {
		if got := failureReason(tc.failure); got != tc.want {
			t.Errorf("%s: failureReason = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestShareFailureGuidancePrefersRelayAddOverConfigImport(t *testing.T) {
	t.Parallel()
	for _, code := range []engine.FailureCode{engine.FailureNetworkUnavailable, engine.FailureAccountStorageError} {
		got := commandFailureMessage(CommandShare, engine.Failure{Code: code})
		if !strings.Contains(got, "wind relay add <url>") || !strings.Contains(got, "--relay") || strings.Contains(got, "config import") {
			t.Errorf("CommandShare(%v) = %q", code, got)
		}
		if getGot := commandFailureMessage(CommandGet, engine.Failure{Code: code}); strings.Contains(getGot, "wind relay add") {
			t.Errorf("CommandGet(%v) appended share relay advice: %q", code, getGot)
		}
	}
}

func TestCleanupFailureReasonRespectsCleanupScope(t *testing.T) {
	t.Parallel()
	runtimeWant := "Could not finish closing transfer resources cleanly."
	for _, failure := range []engine.Failure{
		{Code: engine.FailureUnexpected},
		{Code: engine.FailureOutputFailed},
		{Code: engine.FailureOutputBusy},
		{Code: engine.FailureDeadline, RetryAfter: 5 * time.Second},
		{Code: engine.FailureDestinationBinding, DestinationPath: "/tmp/out", DestinationBinding: engine.DestinationBindingIO},
	} {
		if got := CleanupFailureReason(failure, engine.ReceiveCleanupRuntime); got != runtimeWant {
			t.Errorf("Runtime cleanup(%v) = %q, want %q", failure.Code, got, runtimeWant)
		}
		if got := CleanupFailureReason(failure, engine.ReceiveCleanupNone); got != FailureReason(failure) {
			t.Errorf("Unscoped cleanup(%v) = %q, want FailureReason %q", failure.Code, got, FailureReason(failure))
		}
	}

	for _, tc := range []struct {
		name    string
		failure engine.Failure
		want    string
	}{
		{
			name:    "output deadline uses temporary-file timeout copy",
			failure: engine.Failure{Code: engine.FailureDeadline},
			want:    "Cleaning up temporary files timed out.",
		},
		{
			name:    "output canceled uses temporary-file interruption copy",
			failure: engine.Failure{Code: engine.FailureCanceled},
			want:    "Cleaning up temporary files was interrupted.",
		},
		{
			name:    "output busy advises closing programs before cleanup without retry claim",
			failure: engine.Failure{Code: engine.FailureOutputBusy},
			want:    "Some temporary files are still in use. Close any program holding them open before cleaning up.",
		},
		{
			name:    "output already running names temporary files",
			failure: engine.Failure{Code: engine.FailureOutputOperationAlreadyRunning},
			want:    "Another WindShare command is still using this destination's temporary files.",
		},
		{
			name:    "output needs attention describes unsafe temporary cleanup",
			failure: engine.Failure{Code: engine.FailureOutputNeedsAttention},
			want:    "Temporary download data could not be cleaned up safely.",
		},
		{
			name:    "owned object unknown describes destination change blocking cleanup",
			failure: engine.Failure{Code: engine.FailureOwnedObjectUnknown},
			want:    "Files in the destination changed unexpectedly, so temporary data could not be removed safely.",
		},
		{
			name:    "checkpoint failure describes checkpoint cleanup",
			failure: engine.Failure{Code: engine.FailureCheckpointFailed},
			want:    "Temporary checkpoint data could not be cleaned up safely.",
		},
		{
			name:    "output no space keeps disk space diagnosis in cleanup context",
			failure: engine.Failure{Code: engine.FailureOutputNoSpace},
			want:    "Not enough disk space in the destination while finishing cleanup.",
		},
		{
			name:    "output failed advises checking folder permissions for temporary cleanup",
			failure: engine.Failure{Code: engine.FailureOutputFailed},
			want:    "Could not clean up temporary files in the destination. Check folder permissions.",
		},
		{
			name: "destination binding preserves path and existing-directory cause without -o advice",
			failure: engine.Failure{
				Code:               engine.FailureDestinationBinding,
				DestinationPath:    "/data/out",
				DestinationBinding: engine.DestinationBindingAccessDenied,
			},
			want: `Output directory "/data/out" could not be opened or written: permission denied.`,
		},
		{
			name:    "unexpected output cleanup explains cleanup context",
			failure: engine.Failure{Code: engine.FailureUnexpected},
			want:    "An unexpected error occurred while cleaning up temporary files.",
		},
		{
			name:    "non-output code falls back to FailureReason without losing specifics",
			failure: engine.Failure{Code: engine.FailureRelayUnavailable},
			want:    "The relay is unavailable.",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := CleanupFailureReason(tc.failure, engine.ReceiveCleanupOutput); got != tc.want {
				t.Errorf("Output cleanup = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestGenericDeadlineHasNoConnectionAdvice(t *testing.T) {
	t.Parallel()
	deadline := engine.Failure{Code: engine.FailureDeadline}
	for _, command := range []CommandKind{CommandGet, CommandResumeRetry, CommandShare} {
		if got := commandFailureMessage(command, deadline); got != failureReason(deadline) {
			t.Errorf("command %v added advice without connection context: %q", command, got)
		}
	}
}

func TestSelectionOverlapFailureNamesSelections(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name    string
		overlap *engine.SelectionOverlap
		want    string
	}{
		{
			name:    "one nested",
			overlap: &engine.SelectionOverlap{ContainerPath: "photos", NestedPaths: []string{"photos/2024"}, NestedCount: 1},
			want:    "Selected items overlap: photos/2024 is inside photos, which already includes it. Share photos alone, or remove photos/2024.",
		},
		{
			name:    "all nested listed",
			overlap: &engine.SelectionOverlap{ContainerPath: "proj", NestedPaths: []string{"proj/a", "proj/b"}, NestedCount: 2},
			want:    "Selected items overlap: 2 selections (proj/a, proj/b) are inside proj, which already includes them. Share proj alone, or remove the items inside it.",
		},
		{
			name:    "more nested than listed",
			overlap: &engine.SelectionOverlap{ContainerPath: "proj", NestedPaths: []string{"proj/a", "proj/b", "proj/c"}, NestedCount: 9},
			want:    "Selected items overlap: 9 selections (proj/a, proj/b, proj/c, …) are inside proj, which already includes them. Share proj alone, or remove the items inside it.",
		},
		{
			name:    "same item",
			overlap: &engine.SelectionOverlap{ContainerPath: "photos", NestedPaths: []string{"latest"}, NestedCount: 1, Same: true},
			want:    "Selected items overlap: photos and latest are the same item. Remove one of them.",
		},
		{
			name: "no detail",
			want: "Some selected items are inside another selected directory that already includes them. Share that directory alone, or remove the items inside it.",
		},
	} {
		got := failureReason(engine.Failure{Code: engine.FailureSelectionOverlap, SelectionOverlap: test.overlap})
		if got != test.want {
			t.Errorf("%s: failureReason = %q, want %q", test.name, got, test.want)
		}
	}
}
