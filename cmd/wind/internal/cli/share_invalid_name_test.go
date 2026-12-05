package cli

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/windshare/windshare/internal/diaglog"
)

// A selected root whose own name the catalog rejects exists and is readable;
// reporting it as unavailable sends the user after locks or permissions
// instead of pointing to the offending character and asking for a rename.
func TestShareSelectedRootWithInvalidNameReportsOffendingCharacter(t *testing.T) {
	selected := filepath.Join(t.TempDir(), "notes\u200b.txt")
	if err := os.WriteFile(selected, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	trace := newFakeUserTrace(diaglog.RunStatus{})
	var stderr bytes.Buffer
	app := &App{
		Stdout: io.Discard, Stderr: &stderr,
		openUserTrace: func(diaglog.Target, string, diaglog.RunOptions) (runTraceRecorder, error) {
			return trace, nil
		},
	}
	code := app.Run(context.Background(), []string{"share", selected, "--front-url", "https://front.example",
		"--relay", "https://relay.example", "--trace", filepath.Join(t.TempDir(), "trace.ndjson")})
	if code != ExitUsage {
		t.Fatalf("invalid selected name exit = %d", code)
	}
	text := stderr.String()
	if !strings.Contains(text, "U+200B") || !strings.Contains(text, `notes\u200b.txt`) ||
		strings.Contains(text, "unavailable") {
		t.Fatalf("invalid selected name was not reported with its offending character: %q", text)
	}
	var settled struct {
		Code      string `json:"code"`
		Reason    string `json:"invalid_name_reason"`
		CodePoint string `json:"invalid_name_code_point"`
	}
	for _, rec := range trace.recorded() {
		if rec.Event != "engine_task_observed" {
			continue
		}
		var payload struct {
			Stage   string `json:"stage"`
			Failure *struct {
				Code      string `json:"code"`
				Reason    string `json:"invalid_name_reason"`
				CodePoint string `json:"invalid_name_code_point"`
			} `json:"failure"`
		}
		decodeRecordPayload(t, rec.Payload, &payload)
		if payload.Stage == "task_settled" && payload.Failure != nil {
			settled = *payload.Failure
		}
	}
	if settled.Code != "source_invalid_name" || settled.Reason != "control_or_format" || settled.CodePoint != "U+200B" {
		t.Fatalf("settled failure = %+v, want source_invalid_name/control_or_format/U+200B", settled)
	}
}

func TestShareFilesystemRootReportsRootSelectionFailure(t *testing.T) {
	fsRoot := filepath.VolumeName(t.TempDir()) + string(filepath.Separator)
	trace := newFakeUserTrace(diaglog.RunStatus{})
	var stderr bytes.Buffer
	app := &App{
		Stdout: io.Discard, Stderr: &stderr,
		openUserTrace: func(diaglog.Target, string, diaglog.RunOptions) (runTraceRecorder, error) {
			return trace, nil
		},
	}
	code := app.Run(context.Background(), []string{"share", fsRoot, "--front-url", "https://front.example",
		"--relay", "https://relay.example", "--trace", filepath.Join(t.TempDir(), "trace.ndjson")})
	if code != ExitUsage {
		t.Fatalf("filesystem root exit = %d", code)
	}
	text := stderr.String()
	if !strings.Contains(text, "filesystem or drive root") || strings.Contains(text, "Rename") {
		t.Fatalf("filesystem root was not reported accurately: %q", text)
	}
	var settled string
	for _, rec := range trace.recorded() {
		if rec.Event != "engine_task_observed" {
			continue
		}
		var payload struct {
			Stage   string `json:"stage"`
			Failure *struct {
				Code string `json:"code"`
			} `json:"failure"`
		}
		decodeRecordPayload(t, rec.Payload, &payload)
		if payload.Stage == "task_settled" && payload.Failure != nil {
			settled = payload.Failure.Code
		}
	}
	if settled != "source_filesystem_root" {
		t.Fatalf("settled failure code = %q, want source_filesystem_root", settled)
	}
}
