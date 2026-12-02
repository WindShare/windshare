package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/windshare/windshare/engine/relayconfig"
	"github.com/windshare/windshare/engine/relayprofile"
)

func TestShareWithoutConfiguredCandidatesIsUsageFailure(t *testing.T) {
	disabled := []relayprofile.Candidate{{PublicURL: "https://own.example", AccessKey: "private-access-key"}}
	const (
		importGuidance = "share: configure relay candidates with wind config import <file|->, or pass --relay for this share\n"
		modeDisabled   = "share: relay mode is selected, but no saved relay is enabled; enable one with wind relay enable <url>, run wind relay mode automatic, or pass --relay for this share\n"
		modeEmpty      = "share: relay mode is selected, but no relay is saved; add one with wind relay add <url>, run wind relay mode automatic, or pass --relay for this share\n"
		flagDisabled   = "share: --configured-relays-only uses only enabled saved relays, but no saved relay is enabled; enable one with wind relay enable <url>, or pass --relay for this share\n"
		flagEmpty      = "share: --configured-relays-only uses only enabled saved relays, but no relay is saved; add one with wind relay add <url>, or pass --relay for this share\n"
	)
	// Saved relay settings are repaired with relay add or enable: config import
	// replaces credentials, relay mode and preferences those commands saved.
	for _, test := range []struct {
		name  string
		saved relayconfig.Config
		args  []string
		want  string
	}{
		{"command policy without saved relays", relayconfig.Config{}, []string{"--configured-relays-only"}, flagEmpty},
		{"saved policy without saved relays", relayconfig.Config{ConfiguredOnly: true}, nil, modeEmpty},
		{"saved policy with only disabled relays", relayconfig.Config{ConfiguredOnly: true, Profiles: disabled}, nil, modeDisabled},
		{"command policy with only disabled relays", relayconfig.Config{Profiles: disabled}, []string{"--configured-relays-only"}, flagDisabled},
		{"saved and command policy", relayconfig.Config{ConfiguredOnly: true, Profiles: disabled}, []string{"--configured-relays-only"}, modeDisabled},
		// --relay ignores saved relays, so a rejected override must not blame them.
		{"rejected relay override", relayconfig.Config{Profiles: disabled},
			[]string{"--relay", "http://a.example?x=1", "--relay", "http://a.example?x=2"}, importGuidance},
		{"rejected relay override in selected mode", relayconfig.Config{ConfiguredOnly: true, Profiles: disabled},
			[]string{"--configured-relays-only", "--relay", "http://a.example?x=1", "--relay", "http://a.example?x=2"}, importGuidance},
	} {
		t.Run(test.name, func(t *testing.T) {
			stdout, stderr := new(bytes.Buffer), new(bytes.Buffer)
			app := &App{Stdout: stdout, Stderr: stderr, Stdin: strings.NewReader(""),
				loadShareConfig: func() (relayconfig.Config, error) { return test.saved, nil }}
			t.Cleanup(app.closeTerminalOutput)
			code := app.Run(context.Background(), append([]string{"share", t.TempDir()}, test.args...))
			if code != ExitUsage || stdout.Len() != 0 || stderr.String() != test.want {
				t.Fatalf("exit=%d stdout=%q stderr=%q, want %q", code, stdout.String(), stderr.String(), test.want)
			}
		})
	}
}

// Process status and trace are one contract, even when startup fails before the
// engine can create a task. Neither command is allowed to lose the final event.
func TestNetworkUnavailableStartupPreservesStatusAndTrace(t *testing.T) {
	capability := newGetOutputPreparationCapability(t, "https://relay.example")
	capability.Relays = nil
	capability.NodeAliases = []string{"jp1"}
	encoded, err := capability.URL("https://front.example")
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		command string
		args    []string
	}{
		{"share", []string{t.TempDir()}},
		{"get", []string{encoded, "-o", t.TempDir()}},
	} {
		t.Run(test.command, func(t *testing.T) {
			tracePath := filepath.Join(t.TempDir(), "trace.ndjson")
			stdout, stderr := new(bytes.Buffer), new(bytes.Buffer)
			app := &App{Stdout: stdout, Stderr: stderr, Stdin: strings.NewReader("")}
			t.Cleanup(app.closeTerminalOutput)
			args := append([]string{test.command}, test.args...)
			args = append(args, "--trace", tracePath)
			if code := app.Run(context.Background(), args); code != ExitNetwork || stdout.Len() != 0 {
				t.Fatalf("exit=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
			}
			raw, err := os.ReadFile(tracePath)
			if err != nil {
				t.Fatal(err)
			}
			type traceRecord struct {
				Event   string `json:"event"`
				Command string `json:"command"`
				Payload struct {
					ExitCode int `json:"exit_code"`
					Failure  struct {
						Code string `json:"code"`
					} `json:"failure"`
				} `json:"payload"`
			}
			var failed []traceRecord
			for line := range strings.SplitSeq(strings.TrimSpace(string(raw)), "\n") {
				var record traceRecord
				if err := json.Unmarshal([]byte(line), &record); err != nil {
					t.Fatalf("trace line %q: %v", line, err)
				}
				if record.Event == "command_failed" {
					failed = append(failed, record)
				}
			}
			if len(failed) != 1 || failed[0].Command != test.command || failed[0].Payload.ExitCode != ExitNetwork ||
				failed[0].Payload.Failure.Code != "network_unavailable" {
				t.Fatalf("trace lost the startup failure: %+v\n%s", failed, raw)
			}
		})
	}
}

func TestApplicationInitializationFailurePreservesStatusAndTrace(t *testing.T) {
	capability := newGetOutputPreparationCapability(t, "https://relay.example")
	encoded, err := capability.URL("https://front.example")
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		command string
		args    []string
	}{
		{"share", []string{t.TempDir(), "--relay", "https://relay.example", "--front-url", "https://front.example"}},
		{"get", []string{encoded, "-o", t.TempDir()}},
	} {
		t.Run(test.command, func(t *testing.T) {
			tracePath := filepath.Join(t.TempDir(), "trace.ndjson")
			stdout, stderr := new(bytes.Buffer), new(bytes.Buffer)
			app := &App{Stdout: stdout, Stderr: stderr, Stdin: strings.NewReader("")}
			app.engineConfig.CleanupTimeout = -1
			t.Cleanup(app.closeTerminalOutput)
			args := append([]string{test.command}, test.args...)
			args = append(args, "--trace", tracePath)
			if code := app.Run(context.Background(), args); code != ExitFailure || stdout.Len() != 0 {
				t.Fatalf("exit=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
			}
			output := stderr.String()
			initIdx := strings.Index(output, "initialize application:")
			errIdx := strings.Index(output, "Error:")
			if initIdx < 0 || errIdx < 0 || initIdx >= errIdx {
				t.Fatalf("stderr order = %q", output)
			}
			raw, err := os.ReadFile(tracePath)
			if err != nil {
				t.Fatal(err)
			}
			type traceRecord struct {
				Event   string `json:"event"`
				Command string `json:"command"`
				Payload struct {
					ExitCode int `json:"exit_code"`
					Failure  struct {
						Code string `json:"code"`
					} `json:"failure"`
				} `json:"payload"`
			}
			var events []string
			var failed []traceRecord
			for line := range strings.SplitSeq(strings.TrimSpace(string(raw)), "\n") {
				var record traceRecord
				if err := json.Unmarshal([]byte(line), &record); err != nil {
					t.Fatalf("trace line %q: %v", line, err)
				}
				events = append(events, record.Event)
				if record.Event == "command_failed" {
					failed = append(failed, record)
				}
			}
			if len(failed) != 1 || failed[0].Command != test.command || failed[0].Payload.ExitCode != ExitFailure ||
				failed[0].Payload.Failure.Code != "unexpected" {
				t.Fatalf("trace lost engine initialization failure: %+v\n%s", failed, raw)
			}
			if len(events) < 2 || events[len(events)-2] != "command_failed" || events[len(events)-1] != "trace_summary" {
				t.Fatalf("trace tail = %v\n%s", events, raw)
			}
		})
	}
}
