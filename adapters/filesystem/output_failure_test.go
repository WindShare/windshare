package filesystem

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/engine/output"
	"github.com/windshare/windshare/osfs"
)

func TestSealedFailureSeparatesCleanupRegardlessOfCauseOrder(t *testing.T) {
	primaryCause := errors.New("checkpoint promotion failed")
	closeCauseA := errors.New("close repository failed")
	closeCauseB := errors.New("close destination failed")
	primary, ok := output.SealFailure(primaryCause, output.FailureDiagnostic{Stage: output.FailureCheckpoint})
	if !ok {
		t.Fatal("primary diagnostic was not sealed")
	}
	closeA, ok := output.SealFailure(closeCauseA, output.FailureDiagnostic{Stage: output.FailureClose})
	if !ok {
		t.Fatal("closeA diagnostic was not sealed")
	}
	closeB, ok := output.SealFailure(closeCauseB, output.FailureDiagnostic{Stage: output.FailureClose})
	if !ok {
		t.Fatal("closeB diagnostic was not sealed")
	}
	for _, causes := range [][]error{{primary, closeA, closeB}, {closeA, primary, closeB}} {
		joined := fmt.Errorf("native operation: %w", errors.Join(causes...))
		cleanup := output.FailureForStage(joined, output.FailureClose)
		if !errors.Is(cleanup, closeCauseA) || !errors.Is(cleanup, closeCauseB) || errors.Is(cleanup, primaryCause) {
			t.Fatalf("cleanup claimed unrelated work: %v", cleanup)
		}
	}
	if sealed := sealOutputError(osfs.ErrOutputAlreadyRunning); !errors.Is(sealed, output.ErrOperationAlreadyRunning) {
		t.Fatalf("already-running normalization = %v", sealed)
	}
	var blocking receivecontract.OperationID
	blocking[0] = 0x77
	if sealed := sealOutputError(&osfs.OutputAlreadyRunningError{Operation: blocking}); !errors.Is(sealed, output.ErrOperationAlreadyRunning) {
		t.Fatalf("typed already-running normalization = %v", sealed)
	} else if running, ok := errors.AsType[*output.AlreadyRunningError](sealed); !ok || running.Operation != blocking {
		t.Fatalf("typed already-running preserved op = (%+v, %t)", running, ok)
	}
	if sealed := sealOutputError(osfs.ErrOutputAmbiguous); !errors.Is(sealed, output.ErrOperationAmbiguous) {
		t.Fatalf("ambiguous normalization = %v", sealed)
	}
	if sealed := sealOutputError(&osfs.OutputAttentionError{Reason: osfs.OutputAttentionDestination, Operation: blocking}); sealed == nil {
		t.Fatal("attention normalization returned nil")
	} else if attention, ok := errors.AsType[*output.AttentionError](sealed); !ok || attention.Reason != output.AttentionDestination || attention.Operation != blocking {
		t.Fatalf("attention normalization = (%+v, %t)", attention, ok)
	}
	if sealed := sealOutputError(osfs.ErrOutputBusy); !errors.Is(sealed, output.ErrBusy) {
		t.Fatalf("busy normalization = %v", sealed)
	}
}

func TestSealedFailurePreservesAdapterDetailWithoutLeakingForgedWrappers(t *testing.T) {
	sealed, ok := SealOutputFailure(OutputFailureDiagnostic{
		Stage:            output.FailureDurability,
		NativeErrorClass: NativeErrorAccessDenied,
	})
	if !ok {
		t.Fatal("valid diagnostic was not sealed")
	}
	got, present := output.DiagnosticFor(sealed)
	if !present || got.Stage != output.FailureDurability {
		t.Fatalf("diagnostic=%+v present=%v", got, present)
	}
	if _, forged := output.DiagnosticFor(fmt.Errorf("arbitrary wrapper: %w", sealed)); forged {
		t.Fatal("direct proof traversed untrusted wrapper")
	}
	detail, ok := FailureDetailFor(sealed)
	if !ok || !detail.Valid() || detail.Stage != output.FailureDurability ||
		detail.NativeErrorClass != NativeErrorAccessDenied {
		t.Fatalf("detail=%+v ok=%v", detail, ok)
	}
	if _, ok := FailureDetailFor(errors.New("opaque provider failure")); ok {
		t.Fatal("opaque error produced native failure detail")
	}
	if _, ok := SealOutputFailure(OutputFailureDiagnostic{}); ok {
		t.Fatal("zero diagnostic was sealed")
	}
}

func TestSealOutputErrorSealsNativeDiagnosticWithoutLeakingHostPath(t *testing.T) {
	missingRoot := filepath.Join(t.TempDir(), "secret-host-dir", "missing")
	authority, err := FilesystemOutput{RootPath: missingRoot, CreateRoot: false}.NewOutputAuthority(output.Config{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = authority.Close() })

	bindErr := authority.PrepareDestination(context.Background())
	if bindErr == nil {
		t.Fatal("expected PrepareDestination on missing root to fail")
	}
	if strings.Contains(bindErr.Error(), "secret-host-dir") || strings.Contains(bindErr.Error(), missingRoot) {
		t.Fatalf("sealed error text leaked host path: %q", bindErr.Error())
	}
	diag, ok := output.DiagnosticFor(bindErr)
	if !ok || diag.Stage != output.FailureDestinationBinding ||
		diag.DestinationBinding != output.DestinationBindingNotFound || !diag.Fault.Valid() {
		t.Fatalf("output.DiagnosticFor = (%+v, %t), want destination_binding/not_found with valid fault", diag, ok)
	}
	detail, ok := FailureDetailFor(bindErr)
	if !ok || detail.Stage != output.FailureDestinationBinding || detail.NativeErrorClass != NativeErrorNotFound {
		t.Fatalf("FailureDetailFor = (%+v, %t), want destination_binding/not_found", detail, ok)
	}

	if _, ok := SealOutputFailure(OutputFailureDiagnostic{
		Stage:              output.FailureCreate,
		DestinationBinding: output.DestinationBindingAccessDenied,
	}); ok {
		t.Fatal("destination binding reason on non-binding stage was sealed")
	}
	sealedBinding, ok := SealOutputFailure(OutputFailureDiagnostic{
		Stage:              output.FailureDestinationBinding,
		DestinationBinding: output.DestinationBindingReadOnly,
	})
	if !ok {
		t.Fatal("valid destination binding diagnostic was rejected")
	}
	if got, present := output.DiagnosticFor(sealedBinding); !present ||
		got.Stage != output.FailureDestinationBinding ||
		got.DestinationBinding != output.DestinationBindingReadOnly {
		t.Fatalf("sealed destination binding = (%+v, %t)", got, present)
	}
}

func TestProjectOperationRetirementMapsAllNativeStates(t *testing.T) {
	for _, tc := range []struct {
		native osfs.OutputOperationRetirement
		want   output.OperationRetirement
	}{
		{native: osfs.OutputOperationRetained, want: output.OperationRetained},
		{native: osfs.OutputOperationCleanupPending, want: output.OperationCleanupPending},
		{native: osfs.OutputOperationCleanupReview, want: output.OperationCleanupReview},
		{native: osfs.OutputOperationRetired, want: output.OperationRetired},
	} {
		if got := projectOperationRetirement(tc.native); got != tc.want {
			t.Fatalf("projectOperationRetirement(%v) = %v, want %v", tc.native, got, tc.want)
		}
	}
}

func TestProjectDestinationBindingReasonMapsAllNativeReasons(t *testing.T) {
	for _, tc := range []struct {
		native osfs.OutputDestinationBindingReason
		want   output.DestinationBindingReason
	}{
		{native: osfs.OutputDestinationBindingAccessDenied, want: output.DestinationBindingAccessDenied},
		{native: osfs.OutputDestinationBindingNotFound, want: output.DestinationBindingNotFound},
		{native: osfs.OutputDestinationBindingNotADirectory, want: output.DestinationBindingNotADirectory},
		{native: osfs.OutputDestinationBindingReadOnly, want: output.DestinationBindingReadOnly},
		{native: osfs.OutputDestinationBindingUnsupportedFilesystem, want: output.DestinationBindingUnsupportedFilesystem},
		{native: osfs.OutputDestinationBindingNoSpace, want: output.DestinationBindingNoSpace},
		{native: osfs.OutputDestinationBindingInUse, want: output.DestinationBindingInUse},
		{native: osfs.OutputDestinationBindingIO, want: output.DestinationBindingIO},
		{native: osfs.OutputDestinationBindingChanged, want: output.DestinationBindingChanged},
		{native: osfs.OutputDestinationBindingInvalidPath, want: output.DestinationBindingInvalidPath},
	} {
		if got := projectDestinationBindingReason(tc.native); got != tc.want {
			t.Fatalf("projectDestinationBindingReason(%v) = %v, want %v", tc.native, got, tc.want)
		}
	}
}
