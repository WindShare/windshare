package osfs

import (
	"context"
	"errors"
	"testing"

	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/osfs/internal/output"
)

func TestOutputAuthorityRejectsNilReceiver(t *testing.T) {
	var authority *OutputAuthority
	if err := authority.PrepareDestination(context.Background()); !errors.Is(err, transfer.ErrInvalidOutputBinding) {
		t.Fatalf("nil authority bind = %v, want invalid binding", err)
	}
	if _, err := authority.SelectOperation(
		context.Background(), transfer.SelectionSpec{}, receivecontract.AutomaticOperation(),
	); !errors.Is(err, transfer.ErrInvalidOutputBinding) {
		t.Fatalf("nil authority select = %v, want invalid binding", err)
	}
	if err := authority.Close(); err != nil {
		t.Fatalf("nil authority close = %v", err)
	}
	var operation *OutputOperation
	if _, err := operation.OpenDirectTree(context.Background(), transfer.ReceiveIntent{}); !errors.Is(err, transfer.ErrInvalidOutputBinding) {
		t.Fatalf("nil operation open = %v, want invalid binding", err)
	}
}

func TestOutputOutcomeVocabularyIsClosed(t *testing.T) {
	stages := []struct {
		value OutputFailureStage
		name  string
	}{
		{OutputFailureDestinationBinding, "destination_binding"},
		{OutputFailureInventory, "inventory"},
		{OutputFailureLookup, "lookup"},
		{OutputFailureOpen, "open"},
		{OutputFailureCreate, "create"},
		{OutputFailureCheckpoint, "checkpoint"},
		{OutputFailureDurability, "durability"},
		{OutputFailureClose, "close"},
	}
	for _, stage := range stages {
		if !stage.value.Valid() || stage.value.String() != stage.name {
			t.Fatalf("failure stage %d = %q, want %q", stage.value, stage.value, stage.name)
		}
	}

	nativeClasses := []struct {
		value NativeErrorClass
		name  string
	}{
		{NativeErrorAccessDenied, "access_denied"},
		{NativeErrorSharingViolation, "sharing_violation"},
		{NativeErrorNotFound, "not_found"},
		{NativeErrorInvalidHandle, "invalid_handle"},
		{NativeErrorUnsupported, "unsupported"},
		{NativeErrorIO, "io"},
		{NativeErrorNoSpace, "no_space"},
		{NativeErrorUnknown, "unknown"},
	}
	for _, class := range nativeClasses {
		if !class.value.Valid() || class.value.String() != class.name {
			t.Fatalf("native error class %d = %q, want %q", class.value, class.value, class.name)
		}
	}

	if OutputFailureStage(0).Valid() || OutputFailureStage(255).Valid() ||
		OutputDestinationBindingReason(0).Valid() || OutputDestinationBindingReason(255).Valid() ||
		NativeErrorClass(0).Valid() || NativeErrorClass(255).Valid() {
		t.Fatal("unknown native outcome value was accepted")
	}
	if OutputFailureStage(255).String() != "" || OutputDestinationBindingReason(255).String() != "" || NativeErrorClass(255).String() != "" {
		t.Fatal("native outcome vocabulary is not fail-closed")
	}
	for _, reason := range []struct {
		value OutputDestinationBindingReason
		name  string
	}{
		{OutputDestinationBindingAccessDenied, "access_denied"},
		{OutputDestinationBindingNotFound, "not_found"},
		{OutputDestinationBindingNotADirectory, "not_a_directory"},
		{OutputDestinationBindingReadOnly, "read_only"},
		{OutputDestinationBindingUnsupportedFilesystem, "unsupported_filesystem"},
		{OutputDestinationBindingNoSpace, "no_space"},
		{OutputDestinationBindingInUse, "in_use"},
		{OutputDestinationBindingIO, "io"},
		{OutputDestinationBindingChanged, "changed"},
		{OutputDestinationBindingInvalidPath, "invalid_path"},
	} {
		if !reason.value.Valid() || reason.value.String() != reason.name {
			t.Fatalf("destination binding reason %d = %q, want %q", reason.value, reason.value, reason.name)
		}
	}
	if !(OutputDiagnostic{
		Stage:            OutputFailureDurability,
		NativeErrorClass: NativeErrorSharingViolation,
	}).Valid() {
		t.Fatal("closed native diagnostic was rejected")
	}
}

func TestOutputDiagnosticForAdmitsOnlyCompleteBoundedEvidence(t *testing.T) {
	if (OutputDiagnostic{}).Valid() {
		t.Fatal("zero diagnostic was accepted")
	}
	if (OutputDiagnostic{
		Stage:            OutputFailureDurability,
		NativeErrorClass: 255,
	}).Valid() {
		t.Fatal("unknown native error class was accepted")
	}
	if _, ok := OutputDiagnosticFor(errors.New("untyped provider failure")); ok {
		t.Fatal("untyped provider failure acquired diagnostic authority")
	}
	runtimeFailure := output.DiagnoseFailure(
		OutputFailureInventory,
		errors.New("registry paging failure"),
	)
	if diagnostic, ok := OutputDiagnosticFor(runtimeFailure); !ok ||
		diagnostic.Stage != OutputFailureInventory {
		t.Fatalf("runtime diagnostic projection = (%+v, %t)", diagnostic, ok)
	}
}
