package configcommand

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/windshare/windshare/cmd/wind/internal/command"
	"github.com/windshare/windshare/engine/relayconfig"
	"github.com/windshare/windshare/engine/relayprofile"
)

const importedConfiguration = `{"front_url":"https://front.example/app","profiles":[{"url":"https://private.example?route=one","access_key":"secret-canary"}]}`

type bufferLines struct{ buffer *bytes.Buffer }

func (output bufferLines) WriteLines(records ...string) {
	for _, record := range records {
		_, _ = fmt.Fprintln(output.buffer, strings.TrimSuffix(record, "\n"))
	}
}

func TestImportFromFileAndStdin(t *testing.T) {
	path := filepath.Join(t.TempDir(), "downloaded configuration.json")
	if err := os.WriteFile(path, []byte(importedConfiguration), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, source := range []string{path, "-"} {
		t.Run(source, func(t *testing.T) {
			var output bytes.Buffer
			var saved relayconfig.Config
			runner := Runner{
				Input: strings.NewReader(importedConfiguration), Output: bufferLines{buffer: &output},
				TraceHandler: slog.NewJSONHandler(&output, nil),
				Save: func(config relayconfig.Config) error {
					saved = config
					return nil
				},
			}
			if result := runner.Run(context.Background(), []string{"import", source, "--verbose"}); result != command.ExitOK {
				t.Fatal("import failed:", result, output.String())
			}
			want := []relayprofile.Candidate{{PublicURL: "https://private.example?route=one", AccessKey: "secret-canary"}}
			if !reflect.DeepEqual(saved.Profiles, want) || saved.FrontURL != "https://front.example/app" {
				t.Fatal("import lost address-bound credentials")
			}
			assertPrivateOutput(t, output.String())
			assertImportTrace(t, output.String(), []string{"started", "validated", "committed"})
		})
	}
}

func TestImportReportsOnlySkippedSelections(t *testing.T) {
	const profiles = `[{"url":"https://private.example/é%2Fx?route=secret-canary"},
		{"url":"https://other.example/%C3%A9%2Fy","access_key":"secret-canary"},
		{"url":"https://healthy.example/文件"}]`
	const ambiguousProfile = `"https://private.example/%C3%A9%2Fx?route=secret-canary"`
	const ambiguousSelection = `"https://other.example/é%2Fy"`
	const healthyURL = "https://healthy.example/文件"
	const healthy = `"` + healthyURL + `"`
	for _, tc := range []struct {
		name, active string
		selected     bool
		wantActive   []string
		wantSkipped  []int
		wantBlocked  bool
	}{
		{"partial", ambiguousProfile + "," + healthy + "," + ambiguousSelection, true, []string{healthyURL}, []int{0, 2}, false},
		{"selected empty", ambiguousSelection, true, nil, []int{0}, true},
		{"automatic empty", ambiguousProfile, false, nil, []int{0}, false},
		{"intentionally disabled", healthy, true, []string{healthyURL}, nil, false},
		{"intentionally empty", "", true, nil, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := fmt.Sprintf(`{"profiles":%s,"active_relays":[%s],"configured_relays_only":%t}`, profiles, tc.active, tc.selected)
			var output bytes.Buffer
			var saved relayconfig.Config
			runner := Runner{
				Input: strings.NewReader(input), Output: bufferLines{&output},
				TraceHandler: slog.NewJSONHandler(&output, nil),
				Save: func(config relayconfig.Config) error {
					saved = config
					return nil
				},
			}
			if code := runner.Run(t.Context(), []string{"import", "-", "-v"}); code != command.ExitOK {
				t.Fatal("import failed", code)
			}
			if saved.ConfiguredOnly != tc.selected || !slices.Equal(saved.ActiveRelays, tc.wantActive) {
				t.Fatal("import changed the relay mode or saved the wrong selection")
			}
			// An ambiguous selection cannot invalidate an explicitly authorized profile.
			// Like a deliberately disabled relay, it remains usable for one share.
			const explicit = "https://other.example/%C3%A9%2Fy"
			intent, err := relayconfig.ShareIntent(saved, []string{explicit})
			want := []relayprofile.Candidate{{PublicURL: explicit, AccessKey: "secret-canary"}}
			if err != nil || intent.Mode() != relayprofile.Explicit || !slices.Equal(intent.Candidates(), want) {
				t.Fatal("disabled explicit profile lost its one-share authorization", err)
			}
			got := output.String()
			assertPrivateOutput(t, got)
			if n := len(tc.wantSkipped); n > 0 && !strings.Contains(got, fmt.Sprintf("%d relay", n)) {
				t.Fatalf("missing count of skipped selections: %s", got)
			}
			if strings.Contains(got, "relay list") != (len(tc.wantSkipped) > 0) ||
				strings.Contains(got, "cannot start") != tc.wantBlocked ||
				strings.Count(got, "active_relays[") != len(tc.wantSkipped) {
				t.Fatalf("unexpected import guidance: %s", got)
			}
			for _, index := range tc.wantSkipped {
				if !strings.Contains(got, fmt.Sprintf("active_relays[%d]", index)) {
					t.Fatalf("missing original selection index %d: %s", index, got)
				}
			}
		})
	}
}

func TestImportReportsCommitOutcomeWithoutRetrying(t *testing.T) {
	const ambiguous = `{"profiles":[{"url":"https://private.example/é%2Fx"}],"active_relays":["https://private.example/é%2Fx"]}`
	for _, tc := range []struct {
		cause error
		code  command.ExitCode
		event string
	}{
		{relayconfig.ErrCommitPending, command.ExitOK, "committed"},
		{relayconfig.ErrCommitUnknown, command.ExitFailure, "commit_unknown"},
		{os.ErrPermission, command.ExitFailure, "failed"},
	} {
		t.Run(tc.event, func(t *testing.T) {
			var output bytes.Buffer
			attempts := 0
			runner := Runner{
				Input: strings.NewReader(ambiguous), Output: bufferLines{buffer: &output},
				TraceHandler: slog.NewJSONHandler(&output, nil),
				Save: func(relayconfig.Config) error {
					attempts++
					return errors.Join(tc.cause, errors.New("secret-canary"))
				},
			}
			if code := runner.Run(t.Context(), []string{"import", "-", "--verbose"}); code != tc.code || attempts != 1 {
				t.Fatalf("exit=%v saves=%v", code, attempts)
			}
			assertImportTrace(t, output.String(), []string{"started", "validated", tc.event})
			assertPrivateOutput(t, output.String())
			if !strings.Contains(output.String(), relayconfig.FormatSaveError(tc.cause)) {
				t.Fatal("missing commit diagnostic", output.String())
			}
			if strings.Contains(output.String(), "active_relays[0]") != (tc.code == command.ExitOK) {
				t.Fatal("selection warning did not reflect the commit outcome", output.String())
			}
		})
	}
}

func TestImportFailureDoesNotSaveOrExposePrivateInput(t *testing.T) {
	for _, scenario := range []struct {
		name, input string
		args        []string
		saveError   error
		want        command.ExitCode
		saves       int
	}{
		{name: "unknown action", args: []string{"unknown-action"}, want: command.ExitUsage},
		{name: "missing action", want: command.ExitUsage},
		{name: "missing file", args: []string{"import"}, want: command.ExitUsage},
		{name: "multiple files", args: []string{"import", "-", "secret-canary"}, want: command.ExitUsage},
		{name: "unknown option", args: []string{"import", "--unknown-option"}, want: command.ExitUsage},
		{name: "unreadable file", args: []string{"import", filepath.Join(t.TempDir(), "secret-canary")}, want: command.ExitFailure},
		{name: "invalid input", args: []string{"import", "-"}, input: "secret-canary", want: command.ExitUsage},
		{name: "empty set", args: []string{"import", "-"}, input: `{"profiles":null}`, want: command.ExitUsage},
		{name: "invalid TURN key ID", args: []string{"import", "-", "-v"}, input: `{"profiles":[],"turn_services":[{"id":"cloud","kind":"cloudflare","key_id":"..","api_token":"secret-canary"}]}`, want: command.ExitUsage},
		{name: "empty frontend override", args: []string{"import", "-", "--front-url", ""}, input: importedConfiguration, want: command.ExitUsage},
		{name: "invalid frontend override", args: []string{"import", "-", "--front-url", "wss://secret-canary"}, input: importedConfiguration, want: command.ExitUsage},
		{name: "invalid frontend document", args: []string{"import", "-"}, input: `{"front_url":"https://front.example#secret-canary","profiles":[{"url":"https://relay.example"}]}`, want: command.ExitUsage},
		{name: "trailing document", args: []string{"import", "-"}, input: importedConfiguration + "{}", want: command.ExitUsage},
		{name: "save failure", args: []string{"import", "-", "-v"}, input: importedConfiguration,
			saveError: errors.New("secret-canary"), want: command.ExitFailure, saves: 1},
		{name: "empty WINDSHARE_CONFIG_FILE destination", args: []string{"import", "-", "-v"}, input: importedConfiguration,
			saveError: relayconfig.ErrEmptyConfigFileEnv, want: command.ExitUsage, saves: 1},
		{name: "invalid bootstrap node", args: []string{"import", "-"}, input: `{"profiles":[],"bootstrap_nodes":["https://example.com/subpath"]}`,
			want: command.ExitUsage},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			var output bytes.Buffer
			saves := 0
			runner := Runner{
				Input: strings.NewReader(scenario.input), Output: bufferLines{buffer: &output},
				TraceHandler: slog.NewJSONHandler(&output, nil),
				Save: func(relayconfig.Config) error {
					saves++
					return scenario.saveError
				},
			}
			if result := runner.Run(context.Background(), scenario.args); result != scenario.want || saves != scenario.saves {
				t.Fatalf("result=%v saves=%d", result, saves)
			}
			assertPrivateOutput(t, output.String())
		})
	}
}

// A source that opens but cannot be read is reported as unreadable, not as a
// configuration the user must rewrite.
func TestImportReportsUnreadableSourceInsteadOfInvalidConfiguration(t *testing.T) {
	directory := t.TempDir()
	for _, scenario := range []struct {
		name  string
		input io.Reader
		args  []string
	}{
		{name: "directory argument", args: []string{"import", directory, "-v"}},
		{name: "failing stdin", input: iotest.ErrReader(errors.New("secret-canary")), args: []string{"import", "-", "-v"}},
		{name: "stdin failing after data", input: io.MultiReader(strings.NewReader(`{"profiles":[`), iotest.ErrReader(errors.New("secret-canary"))), args: []string{"import", "-", "-v"}},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			if scenario.input == nil {
				if _, err := os.ReadFile(directory); err == nil {
					t.Skip("this platform reads directories as files")
				}
			}
			var output bytes.Buffer
			saves := 0
			runner := Runner{
				Input: scenario.input, Output: bufferLines{buffer: &output},
				TraceHandler: slog.NewJSONHandler(&output, nil),
				Save: func(relayconfig.Config) error {
					saves++
					return nil
				},
			}
			if result := runner.Run(context.Background(), scenario.args); result != command.ExitFailure || saves != 0 {
				t.Fatalf("result=%v saves=%d output=%s", result, saves, output.String())
			}
			text := output.String()
			if !strings.Contains(text, "config import: cannot read the input file or stdin; saved configuration was not changed") ||
				strings.Contains(text, "invalid sharing configuration") {
				t.Fatalf("unreadable source reported as invalid configuration: %s", text)
			}
			if !strings.Contains(text, `"stage":"read","reason":"source_unreadable"`) {
				t.Fatalf("unreadable source trace lost its read-stage reason: %s", text)
			}
			assertPrivateOutput(t, text)
			assertImportTrace(t, text, []string{"started", "failed"})
		})
	}
}

// jq and python -m json.tool accept repeated members, so the message must name
// the member for the user to find it.
func TestImportNamesRepeatedMember(t *testing.T) {
	var output, trace bytes.Buffer
	runner := Runner{
		Input:        strings.NewReader(`{"profiles":[{"url":"https://a.example","access_key":"secret-canary","URL":"https://private.example"}]}`),
		Output:       bufferLines{buffer: &output},
		TraceHandler: slog.NewJSONHandler(&trace, nil),
		Save:         func(relayconfig.Config) error { t.Fatal("rejected import was saved"); return nil },
	}
	if result := runner.Run(context.Background(), []string{"import", "-", "--verbose"}); result != command.ExitUsage {
		t.Fatal("repeated member was not a usage error:", result)
	}
	want := `config import: invalid sharing configuration; member "URL" appears more than once in profiles[0]`
	if !strings.HasPrefix(output.String(), want) || !strings.Contains(trace.String(), `"reason":"repeated_member"`) {
		t.Fatalf("output=%q trace=%q", output.String(), trace.String())
	}
	assertPrivateOutput(t, output.String()+trace.String())
}

func TestImportReportsTheRejectedRelayField(t *testing.T) {
	var output, trace bytes.Buffer
	runner := Runner{
		Input:  strings.NewReader(`{"profiles":[{"url":"https://good.example"},{"url":"https://relay.123?token=secret-canary","access_key":"secret-canary"}]}`),
		Output: bufferLines{buffer: &output}, TraceHandler: slog.NewJSONHandler(&trace, nil),
		Save: func(relayconfig.Config) error { t.Fatal("rejected import was saved"); return nil },
	}
	if result := runner.Run(context.Background(), []string{"import", "-", "--verbose"}); result != command.ExitUsage {
		t.Fatal("invalid relay was not a usage error:", result)
	}
	for _, detail := range []string{"profiles[1].url", "relay.123", "canonical IP address"} {
		if !strings.Contains(output.String(), detail) {
			t.Errorf("import lost repair detail %q: %s", detail, output.String())
		}
	}
	if !strings.Contains(trace.String(), `"reason":"invalid_relay"`) {
		t.Fatalf("trace lost the rejection category: %s", trace.String())
	}
	assertPrivateOutput(t, output.String()+trace.String())
}

func TestImportSurfacesSpecificValidationAndDestinationDiagnostics(t *testing.T) {
	var output bytes.Buffer
	runner := Runner{
		Input:  strings.NewReader(`{"profiles":[],"bootstrap_nodes":["https://example.com/subpath"]}`),
		Output: bufferLines{buffer: &output},
		Save:   func(relayconfig.Config) error { t.Fatal("rejected import was saved"); return nil },
	}
	if code := runner.Run(context.Background(), []string{"import", "-"}); code != command.ExitUsage {
		t.Fatalf("invalid bootstrap node exit=%v, want ExitUsage", code)
	}
	if !strings.Contains(output.String(), "invalid bootstrap node") {
		t.Fatalf("import discarded specific validator detail: %q", output.String())
	}

	dir := t.TempDir()
	t.Setenv(relayconfig.ConfigFileEnvironment, dir)
	output.Reset()
	saveRunner := Runner{
		Input:  strings.NewReader(importedConfiguration),
		Output: bufferLines{buffer: &output},
		Save:   relayconfig.Replace,
	}
	if code := saveRunner.Run(context.Background(), []string{"import", "-"}); code != command.ExitFailure {
		t.Fatalf("directory save exit=%v, want ExitFailure", code)
	}
	if got := output.String(); !strings.Contains(got, dir) || !strings.Contains(got, "cannot save sharing configuration to "+relayconfig.ConfigFileEnvironment+":") || !strings.Contains(got, "destination must be a regular file") {
		t.Fatalf("save failure lost destination diagnostic: %q", got)
	}
	assertPrivateOutput(t, output.String())

	// Wrapped ErrEmptyConfigFileEnv must not leak outer wrapper text.
	output.Reset()
	wrappedEmptyRunner := Runner{
		Input:  strings.NewReader(importedConfiguration),
		Output: bufferLines{buffer: &output},
		Save: func(relayconfig.Config) error {
			return fmt.Errorf("secret-canary: %w", relayconfig.ErrEmptyConfigFileEnv)
		},
	}
	if code := wrappedEmptyRunner.Run(context.Background(), []string{"import", "-"}); code != command.ExitUsage {
		t.Fatalf("wrapped empty env exit=%v, want ExitUsage", code)
	}
	if !strings.Contains(output.String(), relayconfig.ConfigFileEnvironment+" is set but empty") {
		t.Fatalf("wrapped empty env lost diagnostic: %q", output.String())
	}
	assertPrivateOutput(t, output.String())

	// A save-returned *ConfigError carrying OpLoad preserves its path and origin.
	output.Reset()
	loadConfigErr := &relayconfig.ConfigError{
		Op:     relayconfig.OpLoad,
		Kind:   relayconfig.FailureInvalidContent,
		Origin: relayconfig.OriginEnvironment,
		Path:   filepath.Join(dir, "existing.json"),
		Cause:  relayconfig.ValidateBootstrapNodes([]string{"https://example.com/subpath"}),
	}
	loadErrRunner := Runner{
		Input:  strings.NewReader(importedConfiguration),
		Output: bufferLines{buffer: &output},
		Save:   func(relayconfig.Config) error { return loadConfigErr },
	}
	if code := loadErrRunner.Run(context.Background(), []string{"import", "-"}); code != command.ExitUsage {
		t.Fatalf("ConfigError(OpLoad) exit=%v, want ExitUsage", code)
	}
	if got := output.String(); !strings.Contains(got, loadConfigErr.Path) || !strings.Contains(got, relayconfig.ConfigFileEnvironment) {
		t.Fatalf("ConfigError(OpLoad) lost path or origin: %q", got)
	}
}

func TestImportParsePreservesFrontendValidationCause(t *testing.T) {
	for _, raw := range []string{"", "https://front.example/app\u00a0", "https://front.example/app\u0085", "wss://front.example"} {
		if _, err := parseImport([]string{"-", "--front-url", raw}); !errors.Is(err, relayconfig.ErrFrontURL) {
			t.Fatalf("parseImport lost frontend validation cause for %q: err=%v", raw, err)
		}
	}
	if _, err := parseImport([]string{"-"}); err != nil {
		t.Fatalf("omitted frontend override was rejected: err=%v", err)
	}
}

func TestImportFrontendOverrideReplacesTheDocumentChoice(t *testing.T) {
	var saved relayconfig.Config
	runner := Runner{
		Input: strings.NewReader(importedConfiguration),
		Save:  func(config relayconfig.Config) error { saved = config; return nil },
	}
	if result := runner.Run(context.Background(), []string{"import", "--front-url", "https://another.example", "-"}); result != command.ExitOK {
		t.Fatal("frontend override failed:", result)
	}
	if saved.FrontURL != "https://another.example" || len(saved.Profiles) != 1 || saved.Profiles[0].AccessKey != "secret-canary" {
		t.Fatal("frontend override changed relay authority or failed to replace the document choice")
	}
}

func TestImportHelpAndCancellationHaveNoSideEffects(t *testing.T) {
	saves := 0
	runner := Runner{
		Input: strings.NewReader(importedConfiguration),
		Save:  func(relayconfig.Config) error { saves++; return nil },
	}
	for _, args := range [][]string{{"help"}, {"-h"}, {"-help"}, {"--help"}, {"import", "--help"}, {"import", "-", "--help"}} {
		if result := runner.Run(context.Background(), args); result != command.ExitOK {
			t.Fatalf("help %v failed: %v", args, result)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if result := runner.Run(ctx, []string{"import", "-"}); result != command.ExitFailure {
		t.Fatal("cancelled import succeeded")
	}
	if saves != 0 {
		t.Fatal("help or cancellation saved a selection")
	}
}

func TestImportRequiresInjectedStorageAndInput(t *testing.T) {
	runner := Runner{Input: strings.NewReader(importedConfiguration)}
	if result := runner.Run(context.Background(), []string{"import", "-"}); result != command.ExitFailure {
		t.Fatal("import succeeded without destination authority")
	}
	runner.Input = nil
	if result := runner.Run(context.Background(), []string{"import", "-"}); result != command.ExitFailure {
		t.Fatal("import succeeded without stdin")
	}
}

func assertPrivateOutput(t *testing.T, output string) {
	t.Helper()
	if strings.Contains(output, "secret-canary") || strings.Contains(output, "private.example") {
		t.Fatal("import diagnostics exposed private configuration")
	}
}

func assertImportTrace(t *testing.T, output string, want []string) {
	t.Helper()
	var messages []string
	var operationID string
	for line := range strings.SplitSeq(output, "\n") {
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var event struct {
			Message     string `json:"msg"`
			Operation   string `json:"operation"`
			OperationID string `json:"operation_id"`
		}
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			t.Fatal(err)
		}
		if operationID == "" {
			operationID = event.OperationID
		}
		if event.Operation != "config_import" || operationID == "" || event.OperationID != operationID {
			t.Fatal("import trace lost operation correlation")
		}
		messages = append(messages, event.Message)
	}
	if !reflect.DeepEqual(messages, want) {
		t.Fatal("import trace lost a workflow milestone:", messages)
	}
}

func TestImportParseKeepsTerminatorAndInterleavedSemantics(t *testing.T) {
	for _, args := range [][]string{
		{"--front-url", "--", "relay.json", "-v"},
		{"--front-url=--", "relay.json", "-v"},
	} {
		if _, err := parseImport(args); !errors.Is(err, relayconfig.ErrFrontURL) {
			t.Fatalf("parseImport(%q) = err=%v, want frontend URL error", args, err)
		}
	}
	for _, tc := range []struct {
		args     []string
		source   string
		verbose  bool
		frontURL string
	}{
		{[]string{"relay.json"}, "relay.json", false, ""},
		{[]string{"relay.json", "--verbose"}, "relay.json", true, ""},
		{[]string{"-v", "--", "-profile.json"}, "-profile.json", true, ""},
		{[]string{"--front-url", "https://front.example", "relay.json"}, "relay.json", false, "https://front.example"},
		{[]string{"--", "-"}, "-", false, ""},
		{[]string{"--", "--verbose"}, "--verbose", false, ""},
	} {
		request, err := parseImport(tc.args)
		if err != nil || request.source != tc.source || request.verbose != tc.verbose || request.frontURL != tc.frontURL {
			t.Fatalf("parseImport(%q) = %+v err=%v", tc.args, request, err)
		}
	}
	if _, err := parseImport([]string{"--", "relay.json", "--verbose"}); err == nil {
		t.Fatal("parseImport accepted extra arguments after --")
	}
	if _, err := parseImport([]string{"--help"}); !errors.Is(err, command.ErrHelp) {
		t.Fatalf("parseImport(--help) = err=%v, want ErrHelp", err)
	}
}

func TestImportReportsReservedQueryAndDuplicateRelayIdentity(t *testing.T) {
	for _, test := range []struct {
		name   string
		input  string
		want   []string
		forbid string
	}{
		{
			name:   "reserved share_id query",
			input:  `{"profiles":[{"url":"https://a.example?share_id=1","access_key":"secret-token"}]}`,
			want:   []string{"profiles[0].url", "invalid relay URL", "share_id"},
			forbid: "secret-token",
		},
		{
			name:   "duplicate relay identity",
			input:  `{"profiles":[{"url":"https://a.example?x=1","access_key":"secret-token"},{"url":"https://a.example?x=2"}]}`,
			want:   []string{"same relay identity"},
			forbid: "secret-token",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			var buffer bytes.Buffer
			runner := Runner{
				Input:  strings.NewReader(test.input),
				Output: bufferLines{buffer: &buffer},
				Save: func(relayconfig.Config) error {
					t.Fatal("invalid configuration should not be saved")
					return nil
				},
			}
			if code := runner.Run(context.Background(), []string{"import", "-"}); code != command.ExitUsage {
				t.Fatalf("exit=%v, want ExitUsage; output=%q", code, buffer.String())
			}
			output := buffer.String()
			for _, want := range test.want {
				if !strings.Contains(output, want) {
					t.Errorf("output %q missing %q", output, want)
				}
			}
			if strings.Contains(output, test.forbid) {
				t.Errorf("output %q leaked %q", output, test.forbid)
			}
		})
	}
}
