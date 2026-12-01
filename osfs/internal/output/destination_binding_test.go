package output

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/windshare/windshare/core/diagnostics"
)

func TestDestinationBindingClassificationSeparatesOpenProbeAndSupport(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		step destinationBindingStep
		err  error
		want DestinationBindingReason
	}{
		{"open not a directory", bindingStepOpenContainer, ErrNotDirectory, DestinationBindingNotADirectory},
		{"open missing", bindingStepOpenContainer, fs.ErrNotExist, DestinationBindingNotFound},
		{"open permission denied", bindingStepOpenContainer, fs.ErrPermission, DestinationBindingAccessDenied},
		{"open unsupported", bindingStepOpenContainer, ErrUnsupportedOutput, DestinationBindingUnsupportedFilesystem},
		{"probe permission denied", bindingStepProbeDestination, fs.ErrPermission, DestinationBindingAccessDenied},
		{"probe ENOENT does not claim missing directory", bindingStepProbeDestination, fs.ErrNotExist, 0},
		{"probe ErrNotDirectory does not claim container is file", bindingStepProbeDestination, ErrNotDirectory, 0},
		{"probe unsupported", bindingStepProbeDestination, ErrUnsupportedOutput, DestinationBindingUnsupportedFilesystem},
		{"validate support", bindingStepValidateSupport, ErrUnsupportedOutput, DestinationBindingUnsupportedFilesystem},
		{"contract failure without step", bindingStepNone, fs.ErrPermission, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			diagnosed := diagnoseDestinationBindingFailure(tc.step, tc.err)
			diag, ok := DiagnosticFor(diagnosed)
			if !ok || diag.Stage != FailureDestinationBinding || diag.DestinationBinding != tc.want {
				t.Fatalf("DiagnosticFor = (%+v, %t), want stage=destination_binding reason=%v", diag, ok, tc.want)
			}
		})
	}
	if got := diagnoseDestinationBindingFailure(bindingStepOpenContainer, context.Canceled); !errors.Is(got, context.Canceled) {
		t.Fatalf("cancellation = %v, want context.Canceled", got)
	}
	if _, ok := DiagnosticFor(diagnoseDestinationBindingFailure(bindingStepOpenContainer, context.Canceled)); ok {
		t.Fatal("cancellation should not be wrapped as a destination binding diagnostic")
	}
	for _, invalid := range []Diagnostic{
		{Stage: FailureCreate, DestinationBinding: DestinationBindingAccessDenied},
		{Stage: FailureDestinationBinding, DestinationBinding: DestinationBindingReason(255)},
	} {
		if invalid.Valid() {
			t.Fatalf("invalid diagnostic %+v was accepted", invalid)
		}
	}
}

func TestBindDestinationClassifiesRegularFileNestedChildAndEmitsRedactedTrace(t *testing.T) {
	rootParent := filepath.Join(t.TempDir(), "secret-parent")
	if err := os.MkdirAll(rootParent, 0o755); err != nil {
		t.Fatal(err)
	}
	regularFile := filepath.Join(rootParent, "afile")
	if err := os.WriteFile(regularFile, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	missingDir := filepath.Join(rootParent, "does-not-exist")

	cases := []struct {
		name       string
		rootPath   string
		createRoot bool
		wantReason DestinationBindingReason
		wantUnsafe bool
	}{
		{"regular file", regularFile, true, DestinationBindingNotADirectory, true},
		{"child under regular file", filepath.Join(regularFile, "sub"), true, DestinationBindingNotADirectory, false},
		{"child under regular file when create disabled", filepath.Join(regularFile, "sub"), false, DestinationBindingNotADirectory, false},
		{"missing directory when create disabled", missingDir, false, DestinationBindingNotFound, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stream, err := diagnostics.NewStream(16, time.Now)
			if err != nil {
				t.Fatal(err)
			}
			authority, err := New(Config{
				RootPath:    tc.rootPath,
				CreateRoot:  tc.createRoot,
				Diagnostics: stream.Sink(),
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = authority.Close() })

			bindErr := authority.BindDestination(context.Background())
			if bindErr == nil {
				t.Fatal("expected BindDestination to fail")
			}
			if tc.wantUnsafe && !errors.Is(bindErr, ErrUnsafeNamespace) {
				t.Fatalf("bindErr = %v, want ErrUnsafeNamespace preserved", bindErr)
			}
			diag, ok := DiagnosticFor(bindErr)
			if !ok || diag.Stage != FailureDestinationBinding || diag.DestinationBinding != tc.wantReason {
				t.Fatalf("DiagnosticFor = (%+v, %t), want reason=%v", diag, ok, tc.wantReason)
			}

			_ = stream.Close()
			var sawRejected bool
			for rec := range stream.Records() {
				if rec.Name() != "filesystem_output" {
					continue
				}
				raw, err := json.Marshal(rec.Payload())
				if err != nil {
					t.Fatal(err)
				}
				body := string(raw)
				if strings.Contains(body, "secret-parent") || strings.Contains(body, "afile") {
					t.Fatalf("filesystem_output trace leaked host path: %s", body)
				}
				if rec.Payload().Get("runtime_operation").Text() == "admit_destination" &&
					rec.Payload().Get("runtime_decision").Text() == "rejected" &&
					rec.Payload().Get("failed").Bool() &&
					rec.Payload().Get("failure_stage").Text() == "destination_binding" &&
					rec.Payload().Get("destination_binding_reason").Text() == tc.wantReason.String() {
					sawRejected = true
				}
			}
			if !sawRejected {
				t.Fatalf("missing rejected admit_destination trace for reason %q", tc.wantReason.String())
			}
		})
	}
	if _, err := os.Stat(missingDir); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("CreateRoot=false created missing directory: err=%v", err)
	}
}
