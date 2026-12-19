package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	transferfault "github.com/windshare/windshare/core/transfer/fault"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/output"
)

type failingBindOutputAuthority struct {
	engine.OutputAuthority
	err error
}

func (authority failingBindOutputAuthority) PrepareDestination(context.Context) error {
	return authority.err
}

func (authority failingBindOutputAuthority) Close() error { return nil }

// runReceiveWithUnusableOutput drives the real CLI command with the real
// filesystem output authority (or an injected factory when non-nil). Binding
// runs before any relay work, so dialing is always a test failure.
func runReceiveWithUnusableOutput(t *testing.T, args []string, factory engine.OutputFactory) string {
	t.Helper()
	capability := newGetOutputPreparationCapability(t, "wss://relay.example")
	encoded, err := capability.URL("https://app.example")
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	app := &App{Stderr: &stderr, getOutputFactory: factory}
	app.receiverDial = func(context.Context, engine.ReceiveDialRequest) (engine.ReceiveConnection, error) {
		t.Error("receiver dialed a relay although the output directory could not be bound")
		return nil, context.Canceled
	}
	fullArgs := append(append([]string(nil), args...), encoded)
	if code := app.Run(t.Context(), fullArgs); code != ExitFailure {
		t.Fatalf("args=%v exit=%d stderr=%q", args, code, stderr.String())
	}
	return stderr.String()
}

func TestGetNamesRegularFileAndChildUnderFileAsNotADirectory(t *testing.T) {
	regularFile := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(regularFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		outDir string
	}{
		{"regular file", regularFile},
		{"child under regular file", filepath.Join(regularFile, "sub")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stderr := runReceiveWithUnusableOutput(t, []string{"get", "-o", tc.outDir}, nil)
			want := `Error: Output directory "` + tc.outDir + `" is not a directory. Choose a directory with -o.`
			if !strings.Contains(stderr, want) {
				t.Fatalf("stderr=%q, want %q", stderr, want)
			}
			if strings.Contains(stderr, "could not be updated safely") {
				t.Fatalf("stderr=%q kept generic update error alongside binding error", stderr)
			}
		})
	}
	if data, err := os.ReadFile(regularFile); err != nil || string(data) != "x" {
		t.Fatalf("regular file changed: data=%q err=%v", data, err)
	}
}

func TestResumeRetryRejectsMissingOrFileOutputDirectoryWithoutCreatingIt(t *testing.T) {
	base := t.TempDir()
	missingDir := filepath.Join(base, "absent-dir")
	stderr := runReceiveWithUnusableOutput(t, []string{"resume", "retry", "-o", missingDir}, nil)
	wantMissing := `Error: Output directory "` + missingDir + `" was not found. Check -o.`
	if !strings.Contains(stderr, wantMissing) {
		t.Fatalf("stderr=%q, want %q", stderr, wantMissing)
	}
	if strings.Contains(stderr, "created") || strings.Contains(stderr, "could not be updated safely") {
		t.Fatalf("resume retry stderr=%q contained misleading guidance", stderr)
	}
	if _, err := os.Stat(missingDir); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("resume retry created missing -o directory: err=%v", err)
	}

	regularFile := filepath.Join(base, "afile")
	if err := os.WriteFile(regularFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, outPath := range []string{regularFile, filepath.Join(regularFile, "sub")} {
		fileStderr := runReceiveWithUnusableOutput(t, []string{"resume", "retry", "-o", outPath}, nil)
		wantFile := `Error: Output directory "` + outPath + `" is not a directory. Check -o.`
		if !strings.Contains(fileStderr, wantFile) || strings.Contains(fileStderr, "created") {
			t.Fatalf("resume retry out=%q stderr=%q, want %q", outPath, fileStderr, wantFile)
		}
	}
}

func TestGetRecordsDestinationBindingReasonInTraceWithoutLeakingPath(t *testing.T) {
	base := t.TempDir()
	secretParent := filepath.Join(base, "private-secret-folder")
	if err := os.MkdirAll(secretParent, 0o755); err != nil {
		t.Fatal(err)
	}
	outFile := filepath.Join(secretParent, "not-a-dir")
	if err := os.WriteFile(outFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	tracePath := filepath.Join(base, "binding.ndjson")
	_ = runReceiveWithUnusableOutput(t, []string{"get", "--trace", tracePath, "-o", outFile}, nil)

	body, err := os.ReadFile(tracePath)
	if err != nil {
		t.Fatal(err)
	}
	text := string(body)
	if strings.Contains(text, "private-secret-folder") || strings.Contains(text, "not-a-dir") {
		t.Fatalf("trace leaked host output path: %s", text)
	}
	var sawFSOutput, sawCommandFailed bool
	for line := range strings.SplitSeq(strings.TrimSpace(text), "\n") {
		var rec struct {
			Event   string          `json:"event"`
			Payload json.RawMessage `json:"payload"`
		}
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("decode trace line %q: %v", line, err)
		}
		switch rec.Event {
		case "filesystem_output":
			var payload struct {
				RuntimeOperation         string `json:"runtime_operation"`
				RuntimeDecision          string `json:"runtime_decision"`
				Failed                   bool   `json:"failed"`
				FailureStage             string `json:"failure_stage"`
				DestinationBindingReason string `json:"destination_binding_reason"`
			}
			if err := json.Unmarshal(rec.Payload, &payload); err == nil &&
				payload.RuntimeOperation == "admit_destination" &&
				payload.RuntimeDecision == "rejected" &&
				payload.Failed &&
				payload.FailureStage == "destination_binding" &&
				payload.DestinationBindingReason == "not_a_directory" {
				sawFSOutput = true
			}
		case "command_failed":
			var payload struct {
				ExitCode int `json:"exit_code"`
				Failure  struct {
					Code                     string `json:"code"`
					DestinationBindingReason string `json:"destination_binding_reason"`
				} `json:"failure"`
			}
			if err := json.Unmarshal(rec.Payload, &payload); err == nil &&
				payload.ExitCode == ExitFailure &&
				payload.Failure.Code == "destination_binding_failed" &&
				payload.Failure.DestinationBindingReason == "not_a_directory" {
				sawCommandFailed = true
			}
		}
	}
	if !sawFSOutput || !sawCommandFailed {
		t.Fatalf("trace missing binding diagnostics (fs=%t command_failed=%t):\n%s", sawFSOutput, sawCommandFailed, text)
	}
}

func TestGetExplainsUnwritableOutputDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX directory permission bits")
	}
	parent := filepath.Join(t.TempDir(), "read-only")
	if err := os.Mkdir(parent, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(parent, 0o755) })
	probe := filepath.Join(parent, "probe")
	if err := os.Mkdir(probe, 0o755); err == nil {
		t.Skip("host can still write to a mode 0555 directory")
	}
	outDir := filepath.Join(parent, "downloads")
	stderr := runReceiveWithUnusableOutput(t, []string{"get", "-o", outDir}, nil)
	want := `Error: Output directory "` + outDir + `" could not be created, opened, or written: permission denied. Make it writable, or choose another directory with -o.`
	if !strings.Contains(stderr, want) || strings.Contains(stderr, "could not be updated safely") {
		t.Fatalf("stderr=%q, want %q", stderr, want)
	}
}

func TestReceiveRendersSealedDestinationBindingReasons(t *testing.T) {
	ownershipFault, _ := transferfault.NewOutput(transferfault.ScopeOutputPause, transferfault.OutputOwnership)
	unsupportedFault, _ := transferfault.NewOutput(transferfault.ScopeOutputPause, transferfault.OutputUnsupportedFilesystem)
	outDir := filepath.Join(t.TempDir(), "target")

	for _, tc := range []struct {
		name       string
		command    []string
		diagnostic output.FailureDiagnostic
		want       string
	}{
		{
			name:       "get read-only filesystem",
			command:    []string{"get", "-o", outDir},
			diagnostic: output.FailureDiagnostic{Stage: output.FailureDestinationBinding, DestinationBinding: output.DestinationBindingReadOnly, Fault: ownershipFault},
			want:       `Error: Output directory "` + outDir + `" is on a read-only filesystem. Choose a writable directory with -o.`,
		},
		{
			name:       "get unsupported filesystem",
			command:    []string{"get", "-o", outDir},
			diagnostic: output.FailureDiagnostic{Stage: output.FailureDestinationBinding, DestinationBinding: output.DestinationBindingUnsupportedFilesystem, Fault: unsupportedFault},
			want:       `Error: Output directory "` + outDir + `" is on a filesystem that does not support safe downloads (common on network shares). Choose a directory on a local disk with -o.`,
		},
		{
			name:       "get no space",
			command:    []string{"get", "-o", outDir},
			diagnostic: output.FailureDiagnostic{Stage: output.FailureDestinationBinding, DestinationBinding: output.DestinationBindingNoSpace, Fault: ownershipFault},
			want:       `Error: Output directory "` + outDir + `" has no space left on the device. Free disk space, or choose another directory with -o.`,
		},
		{
			name:       "resume retry in use",
			command:    []string{"resume", "retry", "-o", outDir},
			diagnostic: output.FailureDiagnostic{Stage: output.FailureDestinationBinding, DestinationBinding: output.DestinationBindingInUse, Fault: ownershipFault},
			want:       `Error: Output directory "` + outDir + `" is in use by another program. Close the program using it and retry.`,
		},
		{
			name:       "get destination changed",
			command:    []string{"get", "-o", outDir},
			diagnostic: output.FailureDiagnostic{Stage: output.FailureDestinationBinding, DestinationBinding: output.DestinationBindingChanged, Fault: ownershipFault},
			want:       `Error: Output directory "` + outDir + `" changed before it could be used. Verify the path and retry, or choose another directory with -o.`,
		},
		{
			name:       "get invalid path",
			command:    []string{"get", "-o", outDir},
			diagnostic: output.FailureDiagnostic{Stage: output.FailureDestinationBinding, DestinationBinding: output.DestinationBindingInvalidPath, Fault: ownershipFault},
			want:       `Error: Output directory "` + outDir + `" is not a valid directory path. Choose a valid directory path with -o.`,
		},
		{
			name:       "get unclassified probe failure avoids not-found claim",
			command:    []string{"get", "-o", outDir},
			diagnostic: output.FailureDiagnostic{Stage: output.FailureDestinationBinding, Fault: ownershipFault},
			want:       `Error: Output directory "` + outDir + `" could not be used. Check that -o names a writable directory or a path where one can be created.`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sealed, ok := output.SealFailure(errors.New("bind failed"), tc.diagnostic)
			if !ok {
				t.Fatalf("SealFailure(%+v) failed", tc.diagnostic)
			}
			factory := engine.OutputFactoryFunc(func(engine.OutputConfig) (engine.OutputAuthority, error) {
				return failingBindOutputAuthority{err: sealed}, nil
			})
			stderr := runReceiveWithUnusableOutput(t, tc.command, factory)
			if !strings.Contains(stderr, tc.want) || strings.Contains(stderr, "could not be updated safely") {
				t.Fatalf("stderr=%q, want %q", stderr, tc.want)
			}
		})
	}
}

func TestGetDoesNotCreateMissingOutputDirWhenConnectFails(t *testing.T) {
	base := t.TempDir()
	outDir := filepath.Join(base, "never-created", "nested")
	capability := newGetOutputPreparationCapability(t, "wss://relay.example")
	encoded, err := capability.URL("https://app.example")
	if err != nil {
		t.Fatal(err)
	}
	var dialed atomic.Bool
	var stderr bytes.Buffer
	app := &App{
		Stderr: &stderr,
		// Drive join expiry from a deterministic clock rather than a tiny wall-clock
		// --wait-timeout, which can expire before the receiver worker starts dialing.
		receiverRecoveryOptions: engine.ReceiveRecoverySettings{
			Clock: &getRecoveryClock{},
			TimeoutContext: func(parent context.Context, _ time.Duration) (context.Context, context.CancelFunc) {
				return context.WithCancel(parent)
			},
			InitialWait: time.Second,
			Jitter:      func(delay time.Duration) time.Duration { return delay },
		},
		receiverDial: func(context.Context, engine.ReceiveDialRequest) (engine.ReceiveConnection, error) {
			dialed.Store(true)
			return nil, errors.New("relay unavailable")
		},
	}
	code := app.Run(t.Context(), []string{"get", "-o", outDir, encoded})
	if code != ExitNetwork || !dialed.Load() {
		t.Fatalf("exit=%d dialed=%t stderr=%q; want network failure after preflight and dial attempt", code, dialed.Load(), stderr.String())
	}
	if _, err := os.Lstat(filepath.Join(base, "never-created")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("failed get left missing -o directory behind: err=%v", err)
	}
}

func TestGetRejectsInvalidWindowsDeferredOutputPathBeforeDialing(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows-specific reserved/colon path rules")
	}
	base := t.TempDir()
	outDir := filepath.Join(base, "never-created", "backup-16:30")
	stderr := runReceiveWithUnusableOutput(t, []string{"get", "-o", outDir}, nil)
	want := `Error: Output directory "` + outDir + `" is not a valid directory path. Choose a valid directory path with -o.`
	if !strings.Contains(stderr, want) {
		t.Fatalf("stderr=%q, want %q", stderr, want)
	}
	if _, err := os.Lstat(filepath.Join(base, "never-created")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("invalid deferred -o created parent directory: err=%v", err)
	}
}
