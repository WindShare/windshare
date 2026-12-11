package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/windshare/windshare/cmd/wind/internal/terminalcanvas"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/liveshare"
	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/internal/diaglog"
	"github.com/windshare/windshare/transport/relayv2"
)

func TestCommandRuntimeFansOutWithSharedClock(t *testing.T) {
	var stderr bytes.Buffer
	clock := &fakeCommandClock{now: time.Date(2026, 8, 16, 13, 0, 0, 0, time.UTC)}
	recorder := newFakeUserTrace(diaglog.RunStatus{})
	var gotNow func() time.Time
	app := &App{
		Stderr: &stderr, clock: clock,
		terminalCapabilities: terminalcanvas.CapabilityProviderFunc(func() terminalcanvas.Capabilities {
			return terminalcanvas.Capabilities{}
		}),
		openUserTrace: func(target diaglog.Target, command string, opts diaglog.RunOptions) (runTraceRecorder, error) {
			expected, _ := diaglog.ExactFile("trace.ndjson")
			if target != expected || command != commandShare || opts.Now == nil {
				t.Fatalf("open target=%#v command=%q opts=%+v", target, command, opts)
			}
			gotNow = opts.Now
			return recorder, nil
		},
	}
	options := testExactTraceOptions("trace.ndjson")
	options.verbose = true
	runtime, err := app.newCommandRuntime(commandShare, options)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.Clock() != clock || !gotNow().Equal(clock.now) {
		t.Fatal("runtime did not share the command clock")
	}

	shareOptions := (&App{}).engineShareRequest(shareRequest{}, runtime)
	if !runtime.detailedDiagnosticsEnabled() || !shareOptions.Diagnostics.Enabled() {
		t.Fatal("verbose/trace runtime did not enable detailed diagnostics")
	}
	runtime.PublishShareReady(liveshare.SelectedRootSummary{}, engine.RelayOrigin{Scheme: "wss", Host: "relay.example", Port: 443})
	runtime.Close()
	if !strings.Contains(stderr.String(), "WindShare is ready") {
		t.Fatalf("stderr=%q", stderr.String())
	}
	if got := recorder.recorded(); len(got) != 3 || got[0].Event != "ready" || got[1].Event != "sharing_subject_selected" || got[2].Event != "relay_connected" {
		t.Fatalf("trace events=%#v", got)
	}
}

func TestCommandRuntimeLeavesProtocolHotPathUnobservedByDefault(t *testing.T) {
	runtime, err := (&App{Stderr: bytes.NewBuffer(nil)}).newCommandRuntime(
		commandGet, observationOptions{},
	)
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close()

	shareOptions := (&App{}).engineShareRequest(shareRequest{}, runtime)
	if runtime.detailedDiagnosticsEnabled() || shareOptions.Diagnostics.Enabled() {
		t.Fatal("default runtime enabled detailed diagnostics")
	}
}

func TestCommandRuntimeEnablesDiagnosticsWithoutOpeningUnrequestedTrace(t *testing.T) {
	tests := []struct {
		name         string
		verbose      bool
		trace        bool
		wantDetailed bool
	}{
		{name: "default"},
		{name: "verbose_only", verbose: true, wantDetailed: true},
		{name: "trace_only", trace: true, wantDetailed: true},
		{name: "trace_and_verbose", verbose: true, trace: true, wantDetailed: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			opened := false
			recorder := newFakeUserTrace(diaglog.RunStatus{})
			app := &App{
				Stderr: bytes.NewBuffer(nil),
				openUserTrace: func(diaglog.Target, string, diaglog.RunOptions) (runTraceRecorder, error) {
					opened = true
					return recorder, nil
				},
			}
			options := observationOptions{verbose: test.verbose}
			if test.trace {
				options = testExactTraceOptions("trace.ndjson")
				options.verbose = test.verbose
			}

			runtime, err := app.newCommandRuntime(commandShare, options)
			if err != nil {
				t.Fatal(err)
			}
			defer runtime.Close()

			shareOptions := app.engineShareRequest(shareRequest{}, runtime)
			if opened != test.trace || runtime.traceRecordingEnabled() != test.trace {
				t.Fatalf("trace opened=%t enabled=%t, want %t", opened, runtime.traceRecordingEnabled(), test.trace)
			}
			if runtime.detailedDiagnosticsEnabled() != test.wantDetailed || shareOptions.Diagnostics.Enabled() != test.wantDetailed {
				t.Fatalf("detailed runtime=%t engine=%t, want %t", runtime.detailedDiagnosticsEnabled(), shareOptions.Diagnostics.Enabled(), test.wantDetailed)
			}
		})
	}
}

func TestCommandRuntimeRejectsTraceDashBeforeOpen(t *testing.T) {
	opened := false
	app := &App{
		Stderr: bytes.NewBuffer(nil),
		openUserTrace: func(diaglog.Target, string, diaglog.RunOptions) (runTraceRecorder, error) {
			opened = true
			return newFakeUserTrace(diaglog.RunStatus{}), nil
		},
	}
	if runtime, err := app.newCommandRuntime(
		commandGet, testExactTraceOptions("-"),
	); err != errTraceStandardOutput || runtime != nil {
		t.Fatalf("runtime=%v err=%v", runtime, err)
	}
	if opened {
		t.Fatal("trace opener was called for --trace=-")
	}
}

func TestCommandRuntimeReportsEscapedGeneratedTracePathOnlyToStderr(t *testing.T) {
	var stdout, stderr bytes.Buffer
	recorder := newFakeUserTrace(diaglog.RunStatus{})
	recorder.path = "generated\n\x1b[31m.ndjson"
	app := &App{
		Stdout: &stdout, Stderr: &stderr,
		openUserTrace: func(target diaglog.Target, _ string, _ diaglog.RunOptions) (runTraceRecorder, error) {
			expected, _ := diaglog.RunDirectory("traces")
			if target != expected {
				t.Fatalf("target = %#v, want %#v", target, expected)
			}
			return recorder, nil
		},
	}
	runtime, err := app.newCommandRuntime(commandShare, testDirectoryTraceOptions("traces"))
	if err != nil {
		t.Fatal(err)
	}
	runtime.Close()
	output := stderr.String()
	if strings.Count(output, "Trace: ") != 1 || !strings.Contains(output, `generated\n\x1b[31m.ndjson`) ||
		strings.Contains(output, "generated\n\x1b") {
		t.Fatalf("stderr = %q", output)
	}
	if stdout.Len() != 0 {
		t.Fatalf("stdout = %q", stdout.String())
	}
	if len(recorder.recorded()) != 0 {
		t.Fatalf("generated path became a trace event: %#v", recorder.recorded())
	}
}

func TestCommandRuntimeTraceOpenFailureIsSafeAndActionableAtStartup(t *testing.T) {
	secret := "provider-secret"
	path := "private-name.ndjson"
	cases := []struct {
		name      string
		cause     error
		options   observationOptions
		wantParts []string
	}{
		{
			name:      "exact file exists",
			cause:     diaglog.ErrTraceExists,
			options:   testExactTraceOptions(path),
			wantParts: []string{"trace path already exists", "prior evidence was preserved"},
		},
		{
			name:      "exact file unavailable",
			cause:     diaglog.ErrTraceFileUnavailable,
			options:   testExactTraceOptions(path),
			wantParts: []string{"trace file could not be created", "--trace path, parent directory, and permissions"},
		},
		{
			name:      "file unavailable in directory mode",
			cause:     diaglog.ErrTraceFileUnavailable,
			options:   testDirectoryTraceOptions(path),
			wantParts: []string{"trace directory could not be created or written", "--trace-dir path and its permissions"},
		},
		{
			name:      "directory unavailable",
			cause:     diaglog.ErrTraceDirectoryUnavailable,
			options:   testDirectoryTraceOptions(path),
			wantParts: []string{"trace directory could not be created or written", "--trace-dir path and its permissions"},
		},
		{
			name:      "run id unavailable",
			cause:     diaglog.ErrRunIDUnavailable,
			options:   testExactTraceOptions(path),
			wantParts: []string{"trace could not be opened", "command/output state was untouched"},
		},
		{
			name:      "trace name unavailable",
			cause:     diaglog.ErrTraceNameUnavailable,
			options:   testDirectoryTraceOptions(path),
			wantParts: []string{"trace could not be opened", "command/output state was untouched"},
		},
		{
			name:      "unclassified",
			cause:     errors.New(secret),
			options:   testExactTraceOptions(path),
			wantParts: []string{"trace could not be opened", "command/output state was untouched"},
		},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			var stderr bytes.Buffer
			app := &App{
				Stderr: &stderr,
				openUserTrace: func(diaglog.Target, string, diaglog.RunOptions) (runTraceRecorder, error) {
					return nil, errors.Join(errors.New(secret), test.cause)
				},
			}
			runtime, err := app.newCommandRuntime(commandShare, test.options)
			if err != errUserTraceOpen || runtime != nil {
				t.Fatalf("runtime=%v err=%v, want nil and errUserTraceOpen", runtime, err)
			}
			output := stderr.String()
			for _, want := range test.wantParts {
				if !strings.Contains(output, want) {
					t.Fatalf("stderr=%q missing %q", output, want)
				}
			}
			if strings.Contains(output, secret) || strings.Contains(output, path) {
				t.Fatalf("stderr=%q leaked provider text or path", output)
			}
			if strings.Contains(strings.ToLower(output), "trace is incomplete") {
				t.Fatalf("stderr=%q reused post-run incomplete wording", output)
			}
			if test.options.traceDirectoryMode() && (strings.Contains(output, "--trace ") || strings.Contains(output, "parent directory")) {
				t.Fatalf("stderr=%q gave --trace exact-file hint in --trace-dir mode", output)
			}
		})
	}
}

func TestCommandRuntimeReportsIncompleteOnceWithoutChangingClose(t *testing.T) {
	var stderr bytes.Buffer
	recorder := newFakeUserTrace(diaglog.RunStatus{WriterFailed: true})
	app := &App{
		Stderr: &stderr,
		openUserTrace: func(diaglog.Target, string, diaglog.RunOptions) (runTraceRecorder, error) {
			return recorder, nil
		},
	}
	runtime, err := app.newCommandRuntime(commandGet, testExactTraceOptions("trace.ndjson"))
	if err != nil {
		t.Fatal(err)
	}
	runtime.Close()
	if got := strings.Count(stderr.String(), "Trace is incomplete"); got != 1 {
		t.Fatalf("incomplete warnings=%d stderr=%q", got, stderr.String())
	}
}

func TestRelayDropSummaryIsRetainedAndNotDoubleCountedAtCompletion(t *testing.T) {
	var stderr bytes.Buffer
	recorder := newFakeUserTrace(diaglog.RunStatus{})
	app := &App{
		Stderr: &stderr,
		openUserTrace: func(diaglog.Target, string, diaglog.RunOptions) (runTraceRecorder, error) {
			return recorder, nil
		},
	}
	runtime, err := app.newCommandRuntime(commandGet, testExactTraceOptions("trace.ndjson"))
	if err != nil {
		t.Fatal(err)
	}
	sink := runtime.diagnosticSink()
	sink.Record(relayv2.LifecycleTrace{LinkID: 1, Stage: relayv2.LifecycleTraceDropped, Dropped: 4})
	sink.Lost("relay", 4)
	runtime.Close()
	var lifecycleSeen bool
	for _, rec := range recorder.recorded() {
		if rec.Event == "relay_lifecycle" {
			var payload struct {
				Stage   string `json:"stage"`
				Dropped string `json:"dropped"`
			}
			decodeRecordPayload(t, rec.Payload, &payload)
			lifecycleSeen = payload.Stage == "trace_dropped" && payload.Dropped == "4"
		}
	}
	if !lifecycleSeen || recorder.droppedCount() != 4 {
		t.Fatalf("drop lifecycle=%t dropped=%d", lifecycleSeen, recorder.droppedCount())
	}
	if strings.Count(stderr.String(), "Trace is incomplete") != 1 || strings.Contains(strings.ToLower(stderr.String()), "unexpected") {
		t.Fatalf("stderr=%q", stderr.String())
	}
}

func TestReceiverTerminationStaysTraceOnlyUnlessVerbose(t *testing.T) {
	timeoutRec := diagnostics.New("receiver_termination", diagnostics.Fields{
		"disposition":           diagnostics.Text("fallback_allowed"),
		"transition_provenance": diagnostics.Text("local_negotiation_timeout"),
		"local_stop_reason":     diagnostics.Text("none"),
	})
	unavailableRec := diagnostics.New("receiver_termination", diagnostics.Fields{
		"disposition":            diagnostics.Text("session_unavailable"),
		"transition_provenance":  diagnostics.Text("runtime_stopping"),
		"local_stop_reason":      diagnostics.Text("none"),
		"retained_cause_classes": diagnostics.Array(diagnostics.Text("runtime_closed")),
	})

	t.Run("trace only records diagnostics without printing to stderr", func(t *testing.T) {
		var stderr bytes.Buffer
		recorder := newFakeUserTrace(diaglog.RunStatus{})
		app := &App{
			Stderr: &stderr,
			openUserTrace: func(diaglog.Target, string, diaglog.RunOptions) (runTraceRecorder, error) {
				return recorder, nil
			},
		}
		runtime, err := app.newCommandRuntime(commandGet, testExactTraceOptions("trace.ndjson"))
		if err != nil {
			t.Fatal(err)
		}
		runtime.diagnosticSink().Emit(timeoutRec)
		runtime.diagnosticSink().Emit(unavailableRec)
		runtime.Close()
		if stderr.Len() != 0 {
			t.Fatalf("trace-only stderr = %q, want empty", stderr.String())
		}
		count := 0
		for _, rec := range recorder.recorded() {
			if rec.Event == "receiver_termination" {
				count++
			}
		}
		if count != 2 {
			t.Fatalf("recorded receiver_termination = %d, want 2", count)
		}
	})

	t.Run("verbose prints actionable failure and keeps session_unavailable quiet", func(t *testing.T) {
		var stderr bytes.Buffer
		app := &App{Stderr: &stderr}
		runtime, err := app.newCommandRuntime(commandGet, observationOptions{verbose: true})
		if err != nil {
			t.Fatal(err)
		}
		runtime.diagnosticSink().Emit(timeoutRec)
		runtime.diagnosticSink().Emit(unavailableRec)
		runtime.Close()
		out := stderr.String()
		if !strings.Contains(out, "Peer connection attempt: negotiation timed out.") {
			t.Fatalf("verbose stderr = %q, want peer timeout diagnostic", out)
		}
		if strings.Count(out, "Peer connection attempt:") != 1 {
			t.Fatalf("verbose stderr emitted unexpected extra peer line: %q", out)
		}
	})
}

func newRuntimeTestProgress(t *testing.T) engine.TransferProgress {
	t.Helper()
	receiveID, err := receivecontract.OperationIDFromBytes(bytes.Repeat([]byte{1}, 16))
	if err != nil {
		t.Fatal(err)
	}
	jobID, err := transfer.TransferJobIDFromBytes(bytes.Repeat([]byte{2}, 16))
	if err != nil {
		t.Fatal(err)
	}
	return engine.TransferProgress{
		Operation: receiveID,
		Job:       jobID,
		Snapshot: transfer.ReceiveProgressSnapshot{
			DiscoveredFiles: 1, DiscoveredBytes: 10,
			PublishedFiles: 1, PublishedBytes: 10,
			VerifiedBytes: 10, NewlyVerifiedBytes: 10,
			FileOutcomes:  transfer.FileOutcomeSummary{DownloadedFiles: 1},
			Discovery:     transfer.DiscoveryComplete,
			CountersExact: true,
		},
	}
}

type fakeUserTrace struct {
	mu      sync.Mutex
	records []diaglog.RunRecord
	dropped uint64
	status  diaglog.RunStatus
	path    string
	changed chan struct{}
}

func newFakeUserTrace(status diaglog.RunStatus) *fakeUserTrace {
	return &fakeUserTrace{status: status, changed: make(chan struct{})}
}

func (trace *fakeUserTrace) RecordRun(rec diaglog.RunRecord) bool {
	trace.mu.Lock()
	trace.records = append(trace.records, rec)
	close(trace.changed)
	trace.changed = make(chan struct{})
	trace.mu.Unlock()
	return true
}

func (trace *fakeUserTrace) AddDropped(count uint64) {
	trace.mu.Lock()
	trace.dropped += count
	trace.mu.Unlock()
}

func (trace *fakeUserTrace) Path() string {
	if trace.path != "" {
		return trace.path
	}
	return "trace.ndjson"
}

func (trace *fakeUserTrace) CloseRun() diaglog.RunStatus {
	trace.mu.Lock()
	defer trace.mu.Unlock()
	return diaglog.RunStatus{
		EventsWritten: uint64(len(trace.records)),
		Dropped:       trace.dropped + trace.status.Dropped,
		WriterFailed:  trace.status.WriterFailed,
	}
}

func (trace *fakeUserTrace) recorded() []diaglog.RunRecord {
	trace.mu.Lock()
	defer trace.mu.Unlock()
	return append([]diaglog.RunRecord(nil), trace.records...)
}

func (trace *fakeUserTrace) droppedCount() uint64 {
	trace.mu.Lock()
	defer trace.mu.Unlock()
	return trace.dropped + trace.status.Dropped
}

func decodeRecordPayload(t *testing.T, payload any, target any) {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, target); err != nil {
		t.Fatal(err)
	}
}

func TestCommandRuntimeRealTraceOpenFailuresAreActionable(t *testing.T) {
	root := t.TempDir()
	blocker := filepath.Join(root, "blocker")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name    string
		options observationOptions
		want    string
	}{
		{"missing parent", testExactTraceOptions(filepath.Join(root, "missing", "trace.ndjson")), "trace file could not be created"},
		{"directory path is a file", testDirectoryTraceOptions(blocker), "trace directory could not be created or written"},
		{"directory parent is a file", testDirectoryTraceOptions(filepath.Join(blocker, "traces")), "trace directory could not be created or written"},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			var stderr bytes.Buffer
			app := &App{Stderr: &stderr}
			runtime, err := app.newCommandRuntime(commandGet, test.options)
			if err != errUserTraceOpen || runtime != nil {
				t.Fatalf("runtime=%v err=%v", runtime, err)
			}
			output := stderr.String()
			if !strings.Contains(output, test.want) || strings.Contains(output, root) || strings.Contains(strings.ToLower(output), "trace is incomplete") {
				t.Fatalf("stderr=%q, want %q without path or incomplete wording", output, test.want)
			}
		})
	}
}
