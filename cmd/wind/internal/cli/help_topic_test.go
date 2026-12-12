package cli

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func runHelpTopicCase(t *testing.T, args []string) (string, string, int) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	app := &App{Stdout: &stdout, Stderr: &stderr, Stdin: strings.NewReader("")}
	// Invalid engine config makes any premature engine startup fail visibly.
	app.engineConfig.CleanupTimeout = -1
	code := app.Run(context.Background(), args)
	app.closeTerminalOutput()
	if app.application != nil {
		t.Fatalf("args=%v unexpectedly initialized application engine", args)
	}
	return stdout.String(), stderr.String(), code
}

func TestHelpVerbPrintsTheNamedCommandHelp(t *testing.T) {
	topics := []struct {
		topic string
		equiv []string
	}{
		{"share", []string{"share", "--help"}},
		{"s", []string{"s", "--help"}},
		{"get", []string{"get", "--help"}},
		{"relay", []string{"relay", "--help"}},
		{"account", []string{"account", "--help"}},
		{"config", []string{"config", "--help"}},
		{"doctor", []string{"doctor", "--help"}},
		{"setup", []string{"setup", "--help"}},
		{"resume", []string{"resume", "--help"}},
		{"version", []string{"version", "--help"}},
		{"--version", []string{"version", "--help"}},
		{"-V", []string{"version", "--help"}},
	}
	_, topLevel, _ := runHelpTopicCase(t, []string{"help"})
	for _, helpVerb := range []string{"help", "--help", "-h"} {
		for _, tc := range topics {
			t.Run(helpVerb+" "+tc.topic, func(t *testing.T) {
				stdout, stderr, code := runHelpTopicCase(t, []string{helpVerb, tc.topic})
				_, want, wantCode := runHelpTopicCase(t, tc.equiv)
				if code != ExitOK || wantCode != ExitOK || stdout != "" {
					t.Fatalf("exit=%d equivalent exit=%d stdout=%q stderr=%q", code, wantCode, stdout, stderr)
				}
				if stderr != want {
					t.Fatalf("stderr=%q want %v help %q", stderr, tc.equiv, want)
				}
				if stderr == topLevel {
					t.Fatalf("help %s printed the top-level usage", tc.topic)
				}
			})
		}
	}
}

func TestHelpVerbWithHelpTopicPrintsTopLevelUsage(t *testing.T) {
	_, want, _ := runHelpTopicCase(t, []string{"help"})
	for _, args := range [][]string{{"help", "help"}, {"help", "--help"}, {"-h", "help"}} {
		stdout, stderr, code := runHelpTopicCase(t, args)
		if code != ExitOK || stdout != "" || stderr != want {
			t.Fatalf("args=%v exit=%d stdout=%q stderr=%q", args, code, stdout, stderr)
		}
	}
}

func TestHelpVerbRejectsUnknownTopicLikeUnknownCommand(t *testing.T) {
	_, want, wantCode := runHelpTopicCase(t, []string{"not-a-command"})
	stdout, stderr, code := runHelpTopicCase(t, []string{"help", "not-a-command"})
	if wantCode != ExitUsage || code != ExitUsage || stdout != "" {
		t.Fatalf("exit=%d unknown-command exit=%d stdout=%q stderr=%q", code, wantCode, stdout, stderr)
	}
	if stderr != want || !strings.HasPrefix(stderr, "wind: unknown command \"not-a-command\"\nUsage:\n") {
		t.Fatalf("stderr=%q want %q", stderr, want)
	}
}

func TestHelpVerbRedactsUnknownTopicCapabilities(t *testing.T) {
	canaries, _ := argumentParsingCanaries(t)
	for _, canary := range canaries {
		t.Run(canary.name, func(t *testing.T) {
			stdout, stderr, code := runHelpTopicCase(t, []string{"help", canary.value})
			if code != ExitUsage {
				t.Fatalf("exit=%d stderr=%q", code, stderr)
			}
			assertArgumentCanariesAbsent(t, stdout, stderr, canaries)
		})
	}
}

func TestHelpVerbNeverActsOnTokensAfterTheTopic(t *testing.T) {
	_, completeLink := argumentParsingCanaries(t)
	_, want, _ := runHelpTopicCase(t, []string{"get", "--help"})
	stdout, stderr, code := runHelpTopicCase(t, []string{"help", "get", completeLink})
	if code != ExitOK || stdout != "" || stderr != want {
		t.Fatalf("exit=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
}

func TestHelpVerbWithoutACommandTopicKeepsTopLevelUsage(t *testing.T) {
	_, want, _ := runHelpTopicCase(t, []string{"help"})
	for _, args := range [][]string{
		{"--help", "--verbose"},
		{"-h", "-v"},
		{"help", "-v"},
		{"help", "--json"},
		{"help", "--"},
		{"help", "-"},
		{"help", ""},
		{"-help", "--not-registered"},
	} {
		stdout, stderr, code := runHelpTopicCase(t, args)
		if code != ExitOK || stdout != "" || stderr != want {
			t.Fatalf("args=%q exit=%d stdout=%q stderr=%q", args, code, stdout, stderr)
		}
	}
}

func TestHelpVerbNeverEchoesDashLedTopicValues(t *testing.T) {
	const canary = "SYNTHKEYCANARY0123456789"
	_, want, _ := runHelpTopicCase(t, []string{"help"})
	for _, args := range [][]string{
		{"-h", "--key=" + canary},
		{"help", "--key=" + canary},
		{"--help", "-" + canary},
	} {
		stdout, stderr, code := runHelpTopicCase(t, args)
		if code != ExitOK || stdout != "" || stderr != want || strings.Contains(stderr, canary) {
			t.Fatalf("args=%q exit=%d stdout=%q stderr=%q", args, code, stdout, stderr)
		}
	}
}

// Every command Run dispatches must answer "help <command>" exactly like
// "<command> --help". The help verb forwards through Run, so this list only
// needs to name the commands, not duplicate how they are dispatched.
func TestHelpVerbAnswersEveryDispatchedCommandLikeItsOwnHelp(t *testing.T) {
	for _, name := range []string{
		"share", "s", "get", "relay", "account", "config", "doctor", "setup", "resume", "version",
	} {
		t.Run(name, func(t *testing.T) {
			_, want, wantCode := runHelpTopicCase(t, []string{name, "--help"})
			stdout, stderr, code := runHelpTopicCase(t, []string{"help", name})
			if wantCode != ExitOK || code != wantCode || stdout != "" || stderr != want {
				t.Fatalf("exit=%d want=%d stdout=%q stderr=%q want %q", code, wantCode, stdout, stderr, want)
			}
		})
	}
}

func TestHelpVerbTopicMatchingIsCaseSensitiveLikeCommands(t *testing.T) {
	_, want, wantCode := runHelpTopicCase(t, []string{"Share"})
	stdout, stderr, code := runHelpTopicCase(t, []string{"help", "Share"})
	if wantCode != ExitUsage || code != ExitUsage || stdout != "" || stderr != want {
		t.Fatalf("exit=%d want=%d stdout=%q stderr=%q", code, wantCode, stdout, stderr)
	}
}
