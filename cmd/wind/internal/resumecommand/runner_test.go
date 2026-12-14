package resumecommand

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/windshare/windshare/cmd/wind/internal/command"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/engine"
)

func TestResumeParsersRequireOneExplicitOutputRootAndOrdinal(t *testing.T) {
	root := t.TempDir()
	app, _, _ := newResumeTestApp()

	request, err := app.parser().ParseRoot("resume list", []string{"-o", root})
	if err != nil || request.rootPath != root {
		t.Fatalf("list request=%+v err=%v", request, err)
	}
	discard, err := app.parser().ParseDiscard([]string{"--item", "2", "-o", root})
	if err != nil || discard.rootPath != root || discard.itemNumber != 2 {
		t.Fatalf("discard request=%+v err=%v", discard, err)
	}

	for name, args := range map[string][]string{
		"missing root":       {"--item", "1"},
		"missing item":       {"-o", root},
		"repeated root":      {"-o", root, "-o", root, "--item", "1"},
		"zero item":          {"-o", root, "--item", "0"},
		"noncanonical item":  {"-o", root, "--item", "01"},
		"bulk item syntax":   {"-o", root, "--item", "1,2"},
		"repeated item":      {"-o", root, "--item", "1", "--item", "2"},
		"internal path flag": {"-o", root, "--item", "1", "--path", "records/one"},
		"positional path":    {"-o", root, "--item", "1", "records/one"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := app.parser().ParseDiscard(args); command.ParseExitCode(err) != command.ExitUsage {
				t.Fatalf("invalid discard request was accepted: err=%v", err)
			}
		})
	}
	for name, args := range map[string][]string{
		"missing root":  nil,
		"item handle":   {"-o", root, "--item", "1"},
		"repeated root": {"-o", root, "-o", root},
		"positional":    {"-o", root, "records/one"},
	} {
		t.Run("list "+name, func(t *testing.T) {
			if _, err := app.parser().ParseRoot("resume list", args); command.ParseExitCode(err) != command.ExitUsage {
				t.Fatalf("invalid list request was accepted: err=%v", err)
			}
		})
	}
}

func TestResumeActionHelpSucceedsWithoutOpeningDestinationState(t *testing.T) {
	root := t.TempDir()
	for name, args := range map[string][]string{
		"list short":                   {"list", "-h"},
		"list long after root":         {"list", "-o", root, "--help"},
		"discard short":                {"discard", "-h"},
		"discard long after a request": {"discard", "-o", root, "--item", "1", "--help"},
	} {
		t.Run(name, func(t *testing.T) {
			opener := &fakeResumeStateInventoryOpener{err: errors.New("help opened destination state")}
			app, stdout, stderr := newResumeTestApp()
			app.resumeInventories = opener
			if result := app.Run(context.Background(), append([]string{"resume"}, args...)); result != command.ExitOK {
				t.Fatalf("result=%d stderr=%q", result, stderr.String())
			}
			if opener.calls != 0 || stdout.Len() != 0 {
				t.Fatalf("help reached destination state: calls=%d stdout=%q", opener.calls, stdout.String())
			}
			if !strings.Contains(stderr.String(), "wind resume list") ||
				strings.Contains(stderr.String(), "option") {
				t.Fatalf("stderr=%q", stderr.String())
			}
		})
	}

	// A help spelling consumed as the -o value is a path, not a help request.
	opener := &fakeResumeStateInventoryOpener{err: errors.New("destination unavailable")}
	app, _, _ := newResumeTestApp()
	app.resumeInventories = opener
	if result := app.Run(context.Background(), []string{"resume", "list", "-o", "--help"}); result == command.ExitOK || opener.calls != 1 {
		t.Fatalf("result=%d calls=%d", result, opener.calls)
	}
}

func TestResumeArgumentFailuresReportCauseAndRedactFragments(t *testing.T) {
	const accidentalCapability = "windshare://relay.example/#private-capability"
	app, _, stderr := newResumeTestApp()
	if result := app.Run(context.Background(), []string{
		"resume", "discard", "-o", t.TempDir(), "--item", accidentalCapability,
	}); result != command.ExitUsage {
		t.Fatalf("result=%d", result)
	}
	if strings.Contains(stderr.String(), "private-capability") ||
		!strings.Contains(stderr.String(), "--item must be one canonical positive decimal number") {
		t.Fatalf("stderr=%q", stderr.String())
	}

	app, _, stderr = newResumeTestApp()
	if result := app.Run(context.Background(), []string{"resume", accidentalCapability}); result != command.ExitUsage {
		t.Fatalf("result=%d", result)
	}
	if strings.Contains(stderr.String(), "private-capability") ||
		!strings.Contains(stderr.String(), `unknown action "windshare://relay.example/#<redacted>"`) {
		t.Fatalf("stderr=%q", stderr.String())
	}
}

func TestResumeListGroupsOperationsAndOnlyShowsBlockedChildren(t *testing.T) {
	root := t.TempDir()
	operations := []resumeOperation{
		testResumeOperation("1", resumeOperationIncomplete),
		testResumeOperation("2", resumeOperationResumable),
		{
			ID: testResumeID("3"), State: resumeOperationCleanupPending,
			Attention: "cleanup-uncertain",
		},
		{
			ID: testResumeID("4"), State: resumeOperationNeedsAttention,
			Attention: "operation-ownership-unknown",
			BlockedItems: []resumeBlockedItem{
				{ArtifactPath: "tree/unknown.bin", PathKnown: true, Reason: resumeBlockedPublicationUnknown},
				{Reason: resumeBlockedCheckpointInvalid},
			},
		},
	}
	snapshot, err := newResumeInventorySnapshot(operations, false)
	if err != nil {
		t.Fatal(err)
	}
	inventory := &fakeResumeStateInventory{snapshot: snapshot}
	opener := &fakeResumeStateInventoryOpener{inventory: inventory}
	app, stdout, stderr := newResumeTestApp()
	app.resumeInventories = opener

	if result := app.Run(context.Background(), []string{"resume", "list", "-o", root}); result != command.ExitFailure {
		t.Fatalf("result=%d", result)
	}
	if opener.calls != 1 || opener.rootPath != root {
		t.Fatalf("opener=%+v", opener)
	}
	for _, want := range []string{
		`resume_list_status="needs-attention" operations=4 registry_unknown=false`,
		`resume_operation=1 state="incomplete"`,
		`resume_operation=2 state="resumable"`,
		`resume_operation=3 state="cleanup-pending"`,
		`resume_operation=4 state="operation-needs-attention"`,
		`item-blocked path="tree/unknown.bin" reason="publication-unknown"`,
		`item-blocked path_known=false reason="checkpoint-invalid"`,
	} {
		if !strings.Contains(stdout.String(), want) {
			t.Fatalf("stdout=%q missing=%q", stdout.String(), want)
		}
	}
	for _, forbidden := range []string{
		"intent_digest", "state_generation", "expires", "success_count", "failure_count",
		"diagnostic_reference", "partial", "published", "failed",
	} {
		if strings.Contains(stdout.String(), forbidden) {
			t.Fatalf("stdout exposed %q: %q", forbidden, stdout.String())
		}
	}
	if !strings.Contains(stderr.String(), "no objects were changed") {
		t.Fatalf("stderr=%q", stderr.String())
	}
}

func TestResumeListKeepsBusyAsAvailabilityNotLifecycle(t *testing.T) {
	operation := testResumeOperation("1", resumeOperationIncomplete)
	operation.Running = true
	snapshot, _ := newResumeInventorySnapshot([]resumeOperation{operation}, false)
	app, stdout, _ := newResumeTestApp()
	app.resumeInventories = &fakeResumeStateInventoryOpener{
		inventory: &fakeResumeStateInventory{snapshot: snapshot},
	}

	if result := app.Run(context.Background(), []string{
		"resume", "list", "-o", t.TempDir(),
	}); result != command.ExitOK {
		t.Fatalf("result=%d", result)
	}
	if !strings.Contains(stdout.String(), `state="incomplete"`) ||
		!strings.Contains(stdout.String(), `running=true`) ||
		strings.Contains(stdout.String(), `state="operation-needs-attention"`) {
		t.Fatalf("stdout=%q", stdout.String())
	}
}

func TestResumeListSurfacesUnknownRegistryPagesWithoutDiscardAuthority(t *testing.T) {
	snapshot, _ := newResumeInventorySnapshot(
		[]resumeOperation{testResumeOperation("1", resumeOperationIncomplete)}, true,
	)
	app, stdout, stderr := newResumeTestApp()
	app.resumeInventories = &fakeResumeStateInventoryOpener{
		inventory: &fakeResumeStateInventory{snapshot: snapshot},
	}
	if result := app.Run(context.Background(), []string{
		"resume", "list", "-o", t.TempDir(),
	}); result != command.ExitFailure {
		t.Fatalf("result=%d", result)
	}
	if !strings.Contains(stdout.String(), `resume_list_status="needs-attention"`) ||
		!strings.Contains(stdout.String(), `registry_unknown=true`) ||
		!strings.Contains(stdout.String(), `resume_operation=1 state="incomplete"`) ||
		!strings.Contains(stderr.String(), "no objects were changed") {
		t.Fatalf("stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
}

func TestResumeListSurfacesUnknownOrBusyRootWithoutNativeDetails(t *testing.T) {
	tests := map[string]struct {
		err        error
		wantStatus string
		wantReason string
	}{
		"unknown": {
			err:        errors.New("C:\\private\\control\\record: corrupt checksum"),
			wantStatus: resumeListStatusNeedsAttention,
			wantReason: resumeDestinationUnknownReason,
		},
		"busy": {
			err:        fmt.Errorf("native lock: %w", engine.ErrRecoveryBusy),
			wantStatus: resumeBusyStatus,
			wantReason: "destination-already-in-use",
		},
		"cancelled": {
			err:        context.Canceled,
			wantStatus: resumeCancelledStatus,
			wantReason: resumeCommandCancelledReason,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			app, stdout, stderr := newResumeTestApp()
			app.resumeInventories = &fakeResumeStateInventoryOpener{err: test.err}
			if result := app.Run(context.Background(), []string{
				"resume", "list", "-o", t.TempDir(),
			}); result != command.ExitFailure {
				t.Fatalf("result=%d", result)
			}
			if !strings.Contains(stdout.String(), fmt.Sprintf(`resume_list_status=%q`, test.wantStatus)) ||
				!strings.Contains(stdout.String(), fmt.Sprintf(`reason=%q`, test.wantReason)) {
				t.Fatalf("stdout=%q", stdout.String())
			}
			if strings.Contains(stdout.String()+stderr.String(), "private") ||
				strings.Contains(stdout.String()+stderr.String(), "checksum") {
				t.Fatalf("native detail leaked: stdout=%q stderr=%q", stdout.String(), stderr.String())
			}
		})
	}
}

func TestResumeDiscardRequiresFreshOrdinalAndExactTerminalIntent(t *testing.T) {
	snapshot, _ := newResumeInventorySnapshot(
		[]resumeOperation{testResumeOperation("1", resumeOperationResumable)}, false,
	)
	inventory := &fakeResumeStateInventory{
		snapshot: snapshot,
		discardReport: resumeDiscardReport{
			Status: resumeDiscardStatusDiscarded, ID: testResumeID("1"),
		},
	}
	terminal := &fakeResumeConfirmationTerminal{interactive: true, line: "discard 1"}
	app, stdout, stderr := newResumeTestApp()
	app.resumeInventories = &fakeResumeStateInventoryOpener{inventory: inventory}
	app.resumeConfirmation = terminal

	if result := app.Run(context.Background(), []string{
		"resume", "discard", "-o", t.TempDir(), "--item", "1",
	}); result != command.ExitOK {
		t.Fatalf("result=%d stderr=%q", result, stderr.String())
	}
	if inventory.discardCalls != 1 || inventory.discardID != snapshot.Operations[0].ID || terminal.calls != 1 {
		t.Fatalf("inventory=%+v terminal=%+v", inventory, terminal)
	}
	for _, want := range []string{
		`resume_operation=1 state="resumable"`,
		`Type "discard 1" exactly`,
		".windshare-tmp/<op>/ scratch directory",
		"Published and unrelated destination files are preserved",
	} {
		if !strings.Contains(terminal.prompt, want) {
			t.Fatalf("prompt=%q missing=%q", terminal.prompt, want)
		}
	}
	for _, want := range []string{
		`resume_discard_status="discarded"`,
		`published_files="preserved"`,
		`foreign_objects="preserved"`,
	} {
		if !strings.Contains(stdout.String(), want) {
			t.Fatalf("stdout=%q missing=%q", stdout.String(), want)
		}
	}
}

func TestResumeDiscardRejectsRedirectedInexactUnknownAndRunningSelections(t *testing.T) {
	base, _ := newResumeInventorySnapshot(
		[]resumeOperation{testResumeOperation("1", resumeOperationIncomplete)}, false,
	)
	tests := map[string]struct {
		snapshot resumeInventorySnapshot
		terminal *fakeResumeConfirmationTerminal
		Status   string
	}{
		"redirected": {
			snapshot: base,
			terminal: &fakeResumeConfirmationTerminal{interactive: false, line: "discard 1"},
			Status:   resumeConfirmationStatus,
		},
		"trailing space": {
			snapshot: base,
			terminal: &fakeResumeConfirmationTerminal{interactive: true, line: "discard 1 "},
			Status:   resumeNotConfirmedStatus,
		},
		"unknown registry": {
			snapshot: resumeInventorySnapshot{Operations: base.Operations, RegistryUnknown: true},
			terminal: &fakeResumeConfirmationTerminal{interactive: true, line: "discard 1"},
			Status:   resumeDiscardStatusNeedsAttention,
		},
		"running": {
			snapshot: func() resumeInventorySnapshot {
				operation := testResumeOperation("1", resumeOperationIncomplete)
				operation.Running = true
				result, _ := newResumeInventorySnapshot([]resumeOperation{operation}, false)
				return result
			}(),
			terminal: &fakeResumeConfirmationTerminal{interactive: true, line: "discard 1"},
			Status:   resumeBusyStatus,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			inventory := &fakeResumeStateInventory{snapshot: test.snapshot}
			if name == "unknown registry" {
				inventory.restriction = &engine.RecoveryFailure{Kind: engine.RecoveryFailureNeedsAttention, Reason: resumeRegistryUnknownReason}
			}
			if name == "running" {
				inventory.checkFailure = &engine.RecoveryFailure{Kind: engine.RecoveryFailureBusy, Reason: resumeOperationRunningReason}
			}

			app, stdout, _ := newResumeTestApp()
			app.resumeInventories = &fakeResumeStateInventoryOpener{inventory: inventory}
			app.resumeConfirmation = test.terminal
			if result := app.Run(context.Background(), []string{
				"resume", "discard", "-o", t.TempDir(), "--item", "1",
			}); result != command.ExitFailure {
				t.Fatalf("result=%d", result)
			}
			if inventory.discardCalls != 0 ||
				(name == "unknown registry" || name == "running" || name == "redirected") && test.terminal.calls != 0 {
				t.Fatalf("inventory=%+v terminal=%+v", inventory, test.terminal)
			}
			if !strings.Contains(stdout.String(), fmt.Sprintf(`resume_discard_status=%q`, test.Status)) {
				t.Fatalf("stdout=%q", stdout.String())
			}
		})
	}
}

func TestResumeDiscardReportsCleanupDebtEvenWhenCleanupReturnsAnError(t *testing.T) {
	snapshot, _ := newResumeInventorySnapshot(
		[]resumeOperation{testResumeOperation("1", resumeOperationIncomplete)}, false,
	)
	inventory := &fakeResumeStateInventory{
		snapshot: snapshot,
		discardReport: resumeDiscardReport{
			Status: resumeDiscardStatusCleanupPending, ID: testResumeID("1"),
			Attention: "cleanup-uncertain",
		},
		discardErr: errors.New("private control path should not be printed"),
	}
	app, stdout, stderr := newResumeTestApp()
	app.resumeInventories = &fakeResumeStateInventoryOpener{inventory: inventory}
	app.resumeConfirmation = &fakeResumeConfirmationTerminal{interactive: true, line: "discard 1"}

	if result := app.Run(context.Background(), []string{
		"resume", "discard", "-o", t.TempDir(), "--item", "1",
	}); result != command.ExitFailure {
		t.Fatalf("result=%d", result)
	}
	if !strings.Contains(stdout.String(), `resume_discard_status="cleanup-pending"`) ||
		!strings.Contains(stdout.String(), `reason="cleanup-uncertain"`) ||
		!strings.Contains(stderr.String(), "owned cleanup is incomplete") ||
		strings.Contains(stdout.String()+stderr.String(), "private control path") {
		t.Fatalf("stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
}

func TestResumeDiscardKeepsACompletedOutcomeWhenAuthorityCloseFails(t *testing.T) {
	snapshot, _ := newResumeInventorySnapshot(
		[]resumeOperation{testResumeOperation("1", resumeOperationIncomplete)}, false,
	)
	inventory := &fakeResumeStateInventory{
		snapshot: snapshot,
		discardReport: resumeDiscardReport{
			Status: resumeDiscardStatusDiscarded, ID: testResumeID("1"),
		},
		discardErr: errors.New("close failed"),
	}
	app, stdout, stderr := newResumeTestApp()
	app.resumeInventories = &fakeResumeStateInventoryOpener{inventory: inventory}
	app.resumeConfirmation = &fakeResumeConfirmationTerminal{interactive: true, line: "discard 1"}
	if result := app.Run(context.Background(), []string{
		"resume", "discard", "-o", t.TempDir(), "--item", "1",
	}); result != command.ExitFailure {
		t.Fatalf("result=%d", result)
	}
	if !strings.Contains(stdout.String(), `resume_discard_status="discarded"`) ||
		!strings.Contains(stderr.String(), "was discarded") ||
		strings.Contains(stdout.String()+stderr.String(), "close failed") {
		t.Fatalf("stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
}

func TestResumeSurfaceHasNoLegacyGlobalOrTerminalHistoryCommands(t *testing.T) {
	for _, action := range []string{"cleanup", "status", "delete", "purge", "cancel", "pause", "complete"} {
		app, _, stderr := newResumeTestApp()
		if result := app.Run(context.Background(), []string{"resume", action}); result != command.ExitUsage {
			t.Fatalf("action=%q result=%d", action, result)
		}
		if !strings.Contains(stderr.String(), "unknown action") {
			t.Fatalf("action=%q stderr=%q", action, stderr.String())
		}
	}
	app, _, stderr := newResumeTestApp()
	if result := app.Run(context.Background(), []string{"resume", "help"}); result != command.ExitOK {
		t.Fatalf("result=%d", result)
	}
	help := stderr.String()
	for _, want := range []string{"resume list", "resume discard", ".windshare-tmp/<op>/ scratch directory", "published and unrelated destination files stay"} {
		if !strings.Contains(help, want) {
			t.Fatalf("help=%q missing=%q", help, want)
		}
	}
	for _, forbidden := range []string{"resume cleanup", "legacy", "--path", "--all", "terminal state", "identity-matched"} {
		if strings.Contains(help, forbidden) {
			t.Fatalf("help=%q exposed=%q", help, forbidden)
		}
	}
	// Standalone resumecommand exposes only list and discard, so help and execution stay aligned.
	for _, args := range [][]string{{"help", "list"}, {"help", "discard"}} {
		app, stdout, stderr := newResumeTestApp()
		if result := app.Run(context.Background(), append([]string{"resume"}, args...)); result != command.ExitOK || stdout.Len() != 0 || stderr.String() != help {
			t.Fatalf("args=%q result=%d stdout=%q stderr=%q", args, result, stdout.String(), stderr.String())
		}
	}
	for _, args := range [][]string{{"retry"}, {"help", "retry"}} {
		app, stdout, stderr := newResumeTestApp()
		if result := app.Run(context.Background(), append([]string{"resume"}, args...)); result != command.ExitUsage || stdout.Len() != 0 || !strings.Contains(stderr.String(), `unknown action "retry"`) {
			t.Fatalf("standalone args=%q result=%d stdout=%q stderr=%q", args, result, stdout.String(), stderr.String())
		}
	}
}

func TestResumeCommandSupportsOptionalRetryLeafAndLazyExecution(t *testing.T) {
	const secret = "RETRYSECRETCANARY12345"
	var stderr bytes.Buffer
	output := testDiagnosticOutput{writer: &stderr}
	var executed []Request
	var retryRuns int
	var retryArgs []string

	cmd := Command(
		output,
		func(_ context.Context, req Request) command.ExitCode {
			executed = append(executed, req)
			return command.ExitOK
		},
		command.Node{
			Name: "retry",
			Run: func(_ context.Context, args []string) command.ExitCode {
				retryRuns++
				retryArgs = append([]string(nil), args...)
				return command.ExitOK
			},
			Help: func() command.ExitCode {
				output.WriteLines("custom-retry-help")
				return command.ExitOK
			},
		},
	)

	if code := cmd.Execute(context.Background(), []string{"help", "retry", secret}); code != command.ExitOK || stderr.String() != "custom-retry-help\n" {
		t.Fatalf("help retry got (%d, %q)", code, stderr.String())
	}
	if retryRuns != 0 || len(executed) != 0 || strings.Contains(stderr.String(), secret) {
		t.Fatalf("help retry ran command or leaked secret: retryRuns=%d executed=%v stderr=%q", retryRuns, executed, stderr.String())
	}

	stderr.Reset()
	if code := cmd.Execute(context.Background(), []string{"retry", "--operation", "abc"}); code != command.ExitOK || retryRuns != 1 || strings.Join(retryArgs, " ") != "--operation abc" {
		t.Fatalf("retry execute got (%d, runs=%d, args=%q)", code, retryRuns, retryArgs)
	}

	stderr.Reset()
	if code := cmd.Execute(context.Background(), []string{"list", "--help"}); code != command.ExitOK || len(executed) != 0 {
		t.Fatalf("list --help got (%d, executed=%v)", code, executed)
	}

	root := t.TempDir()
	if code := cmd.Execute(context.Background(), []string{"list", "-o", root}); code != command.ExitOK || len(executed) != 1 || executed[0].action != "list" {
		t.Fatalf("list execute got (%d, executed=%+v)", code, executed)
	}
}

func TestStdioResumeConfirmationAndOutputBoundaries(t *testing.T) {
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reader.Close(); _ = writer.Close() })
	if terminal := newStdioResumeConfirmationTerminal(reader, writer, testDiagnosticOutput{writer: writer}); terminal.Interactive() {
		t.Fatal("pipe-backed confirmation was treated as a terminal")
	}

	output := &bytes.Buffer{}
	terminal := stdioResumeConfirmationTerminal{
		input: strings.NewReader("discard 3\r\nignored\n"), output: testDiagnosticOutput{writer: output}, interactive: true,
	}
	line, err := terminal.ReadLine(context.Background(), "confirm: ")
	if err != nil || line != "discard 3" || output.String() != "confirm: \n" {
		t.Fatalf("line=%q output=%q err=%v", line, output.String(), err)
	}
	if err := (streamResumeOutput{result: shortResumeWriter{}}).WriteResult("checkpoint"); !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("short write error=%v", err)
	}
}

func testResumeOperation(fill string, state resumeOperationState) resumeOperation {
	return resumeOperation{ID: testResumeID(fill), State: state}
}

type testDiagnosticOutput struct {
	writer io.Writer
}

func (output testDiagnosticOutput) WriteLines(records ...string) {
	if output.writer != nil {
		for _, record := range records {
			_, _ = fmt.Fprintln(output.writer, strings.TrimSuffix(record, "\n"))
		}
	}
}

func (output testDiagnosticOutput) Logf(format string, args ...any) {
	output.WriteLines(fmt.Sprintf(format, args...))
}

type resumeTestApp struct {
	stdout io.Writer
	stderr io.Writer
	stdin  io.Reader

	resumeInventories  resumeStateInventoryOpener
	resumeConfirmation resumeConfirmationTerminal
}

func newResumeTestApp() (*resumeTestApp, *bytes.Buffer, *bytes.Buffer) {
	stdout := &bytes.Buffer{}
	stderr := &bytes.Buffer{}
	return &resumeTestApp{
		stdout: stdout,
		stderr: stderr,
		stdin:  strings.NewReader(""),
	}, stdout, stderr
}

func (app *resumeTestApp) Run(ctx context.Context, args []string) command.ExitCode {
	if len(args) == 0 || args[0] != "resume" {
		return command.ExitUsage
	}
	return app.runner().Run(ctx, args[1:])
}

func (app *resumeTestApp) parser() flagRequestParser {
	return flagRequestParser{}
}

func (app *resumeTestApp) runner() Runner {
	inventories := app.resumeInventories
	if inventories == nil {
		inventories = filesystemResumeStateInventoryOpener{}
	}
	confirmation := app.resumeConfirmation
	if confirmation == nil {
		confirmation = newStdioResumeConfirmationTerminal(app.stdin, app.stderr, testDiagnosticOutput{writer: app.stderr})
	}
	logger := testDiagnosticOutput{writer: app.stderr}
	return newRunner(resumeDependencies{
		inventories:  inventories,
		confirmation: confirmation,
		parser:       app.parser(),
		renderer:     textRenderer{},
		output: streamResumeOutput{
			result: app.stdout,
			usage:  testDiagnosticOutput{writer: app.stderr},
		},
		logger: logger,
	})
}

type fakeResumeStateInventoryOpener struct {
	inventory resumeStateInventory
	err       error
	calls     int
	rootPath  string
}

func (opener *fakeResumeStateInventoryOpener) OpenResumeStateInventory(
	_ context.Context,
	rootPath string,
) (resumeStateInventory, error) {
	opener.calls++
	opener.rootPath = rootPath
	return opener.inventory, opener.err
}

type fakeResumeStateInventory struct {
	snapshot       resumeInventorySnapshot
	snapshotErr    error
	discardReport  resumeDiscardReport
	discardErr     error
	discardCalls   int
	discardID      receivecontract.OperationID
	restriction    *engine.RecoveryFailure
	checkFailure   *engine.RecoveryFailure
	discardFailure *engine.RecoveryFailure
}

func (inventory *fakeResumeStateInventory) Snapshot() (resumeInventorySnapshot, error) {
	return inventory.snapshot.Clone(), inventory.snapshotErr
}

func (inventory *fakeResumeStateInventory) DiscardRestriction() *engine.RecoveryFailure {
	return inventory.restriction
}

func (inventory *fakeResumeStateInventory) CheckDiscard(receivecontract.OperationID) *engine.RecoveryFailure {
	return inventory.checkFailure
}

func (inventory *fakeResumeStateInventory) Discard(
	_ context.Context,
	id receivecontract.OperationID,
) engine.RecoveryDiscardResult {
	inventory.discardCalls++
	inventory.discardID = id
	return engine.RecoveryDiscardResult{Report: inventory.discardReport, Err: inventory.discardErr, Failure: inventory.discardFailure}
}

type fakeResumeConfirmationTerminal struct {
	interactive bool
	line        string
	err         error
	calls       int
	prompt      string
}

func (terminal *fakeResumeConfirmationTerminal) Interactive() bool {
	return terminal.interactive
}

func (terminal *fakeResumeConfirmationTerminal) ReadLine(
	_ context.Context,
	prompt string,
) (string, error) {
	terminal.calls++
	terminal.prompt = prompt
	return terminal.line, terminal.err
}

type shortResumeWriter struct{}

func (shortResumeWriter) Write(value []byte) (int, error) {
	if len(value) == 0 {
		return 0, nil
	}
	return len(value) - 1, nil
}

func testResumeID(fill string) receivecontract.OperationID {
	raw, _ := hex.DecodeString(strings.Repeat(fill, 32))
	id, _ := receivecontract.OperationIDFromBytes(raw)
	return id
}
