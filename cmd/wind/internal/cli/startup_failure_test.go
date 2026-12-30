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
	disabled := []relayprofile.Candidate{{PublicURL: "https://own.example?token=private-query-token", AccessKey: "private-access-key"}}
	// Saved relay settings are repaired with relay add or enable: config import
	// replaces credentials, relay mode, and preferences those commands saved.
	for _, test := range []struct {
		name           string
		saved          relayconfig.Config
		args           []string
		mustContain    []string
		mustNotContain []string
	}{
		{
			name:           "command policy without saved relays",
			saved:          relayconfig.Config{},
			args:           []string{"--configured-relays-only"},
			mustContain:    []string{"--configured-relays-only", "no relay is saved", "wind relay add <url>", "--relay"},
			mustNotContain: []string{"config import", "wind relay enable", "wind relay mode automatic"},
		},
		{
			name:           "saved policy without saved relays",
			saved:          relayconfig.Config{ConfiguredOnly: true},
			mustContain:    []string{"relay mode is selected", "no relay is saved", "wind relay add <url>", "wind relay mode automatic", "--relay"},
			mustNotContain: []string{"config import", "wind relay enable"},
		},
		{
			name:           "saved policy with only disabled relays",
			saved:          relayconfig.Config{ConfiguredOnly: true, Profiles: disabled},
			mustContain:    []string{"relay mode is selected", "no saved relay is enabled", "wind relay list", "wind relay enable <url>", "wind relay mode automatic", "--relay"},
			mustNotContain: []string{"config import", "private-access-key", "private-query-token"},
		},
		{
			name:           "command policy with only disabled relays",
			saved:          relayconfig.Config{Profiles: disabled},
			args:           []string{"--configured-relays-only"},
			mustContain:    []string{"--configured-relays-only", "no saved relay is enabled", "wind relay list", "wind relay enable <url>", "--relay"},
			mustNotContain: []string{"config import", "wind relay mode automatic", "private-access-key", "private-query-token"},
		},
		{
			name:           "saved and command policy with only disabled relays",
			saved:          relayconfig.Config{ConfiguredOnly: true, Profiles: disabled},
			args:           []string{"--configured-relays-only"},
			mustContain:    []string{"relay mode is selected", "--configured-relays-only", "no saved relay is enabled", "wind relay list", "wind relay enable <url>", "--relay"},
			mustNotContain: []string{"config import", "wind relay mode automatic", "private-access-key", "private-query-token"},
		},
		{
			name:           "saved and command policy without saved relays",
			saved:          relayconfig.Config{ConfiguredOnly: true},
			args:           []string{"--configured-relays-only"},
			mustContain:    []string{"relay mode is selected", "--configured-relays-only", "no relay is saved", "wind relay add <url>", "--relay"},
			mustNotContain: []string{"config import", "wind relay enable", "wind relay mode automatic"},
		},
		// --relay ignores saved relays, so a rejected override reports the exact
		// selection error instead of blaming saved state or telling the user to pass --relay.
		{
			name:           "rejected duplicate relay override",
			saved:          relayconfig.Config{Profiles: disabled},
			args:           []string{"--relay", "http://a.example?x=1", "--relay", "http://a.example?x=2"},
			mustContain:    []string{"same relay identity"},
			mustNotContain: []string{"config import", "invalid sharing configuration", "pass --relay", "wind relay enable", "wind relay add"},
		},
		{
			name:           "rejected duplicate relay override in selected mode",
			saved:          relayconfig.Config{ConfiguredOnly: true, Profiles: disabled},
			args:           []string{"--configured-relays-only", "--relay", "http://a.example?x=1", "--relay", "http://a.example?x=2"},
			mustContain:    []string{"same relay identity"},
			mustNotContain: []string{"config import", "invalid sharing configuration", "pass --relay", "wind relay enable", "wind relay add"},
		},
		{
			name:           "rejected reserved share_id query override",
			saved:          relayconfig.Config{ConfiguredOnly: true, Profiles: disabled},
			args:           []string{"--relay", "https://a.example?share_id=1"},
			mustContain:    []string{"invalid relay URL", "share_id"},
			mustNotContain: []string{"config import", "pass --relay", "wind relay enable", "wind relay add"},
		},
		{
			name:           "invalid active relay is not misclassified as missing saved relays",
			saved:          relayconfig.Config{ConfiguredOnly: true, SelectionOrder: []string{"https://a.example?share_id=1"}},
			mustContain:    []string{"invalid relay URL", "share_id"},
			mustNotContain: []string{"config import", "no relay is saved", "wind relay add"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			stdout, stderr := new(bytes.Buffer), new(bytes.Buffer)
			app := &App{Stdout: stdout, Stderr: stderr, Stdin: strings.NewReader(""),
				loadShareConfig: func() (relayconfig.Config, error) { return test.saved, nil }}
			t.Cleanup(app.closeTerminalOutput)
			code := app.Run(context.Background(), append([]string{"share", t.TempDir()}, test.args...))
			output := stderr.String()
			if code != ExitUsage || stdout.Len() != 0 || !strings.HasPrefix(output, "share: ") {
				t.Fatalf("exit=%d stdout=%q stderr=%q", code, stdout.String(), output)
			}
			for _, want := range test.mustContain {
				if !strings.Contains(output, want) {
					t.Errorf("stderr %q missing %q", output, want)
				}
			}
			for _, forbid := range test.mustNotContain {
				if strings.Contains(output, forbid) {
					t.Errorf("stderr %q unexpectedly contained %q", output, forbid)
				}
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
