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

func TestHelpVerbPrintsCommandAndSubcommandHelp(t *testing.T) {
	_, topLevel, _ := runHelpTopicCase(t, []string{"help"})
	if !strings.Contains(topLevel, "wind help [command [subcommand]]") {
		t.Fatalf("top-level usage does not advertise help synopsis: %q", topLevel)
	}

	topics := [][]string{
		{"share"},
		{"s"},
		{"get"},
		{"relay"},
		{"relay", "add"},
		{"relay", "onboard"},
		{"relay", "cancel"},
		{"relay", "list"},
		{"account"},
		{"account", "login"},
		{"config"},
		{"config", "import"},
		{"doctor"},
		{"doctor", "network"},
		{"setup"},
		{"setup", "network"},
		{"resume"},
		{"resume", "retry"},
		{"resume", "list"},
		{"resume", "discard"},
		{"version"},
	}
	for _, topic := range topics {
		t.Run("wind help "+strings.Join(topic, " "), func(t *testing.T) {
			equiv := append(append([]string(nil), topic...), "--help")
			_, want, wantCode := runHelpTopicCase(t, equiv)
			stdout, stderr, code := runHelpTopicCase(t, append([]string{"help"}, topic...))
			if code != ExitOK || wantCode != ExitOK || stdout != "" {
				t.Fatalf("exit=%d equivalent exit=%d stdout=%q stderr=%q", code, wantCode, stdout, stderr)
			}
			if stderr != want {
				t.Fatalf("stderr=%q want %v help %q", stderr, equiv, want)
			}
			if stderr == topLevel {
				t.Fatalf("help %v printed the top-level usage", topic)
			}
			if len(topic) == 2 {
				nestedArgs := []string{topic[0], "help", topic[1]}
				nestedOut, nestedErr, nestedCode := runHelpTopicCase(t, nestedArgs)
				if nestedCode != ExitOK || nestedOut != "" || nestedErr != want {
					t.Fatalf("args=%v exit=%d stdout=%q stderr=%q want %q", nestedArgs, nestedCode, nestedOut, nestedErr, want)
				}
			}
		})
	}
}

func TestHelpFlagsAlwaysPrintCurrentCommandUsageWithoutConsumingFollowingTokens(t *testing.T) {
	canaries, completeLink := argumentParsingCanaries(t)
	const secret = "SYNTHKEYCANARY0123456789"
	_, topLevel, _ := runHelpTopicCase(t, []string{"help"})

	for _, helpFlag := range []string{"-h", "-help", "--help"} {
		for _, trailing := range [][]string{
			nil,
			{"-V"},
			{"--version"},
			{"-v"},
			{"--verbose"},
			{"get"},
			{"foo.txt"},
			{"--key=" + secret},
			{secret},
			{completeLink},
		} {
			args := append([]string{helpFlag}, trailing...)
			stdout, stderr, code := runHelpTopicCase(t, args)
			if code != ExitOK || stdout != "" || stderr != topLevel {
				t.Fatalf("args=%q exit=%d stdout=%q stderr=%q", args, code, stdout, stderr)
			}
			if strings.Contains(stderr, secret) {
				t.Fatalf("args=%q echoed secret: %q", args, stderr)
			}
			assertArgumentCanariesAbsent(t, stdout, stderr, canaries)
		}
	}

	for _, group := range []string{"relay", "resume", "account", "config", "doctor", "setup"} {
		_, groupUsage, _ := runHelpTopicCase(t, []string{group, "--help"})
		for _, args := range [][]string{
			{group, "-h", "nosuch"},
			{group, "--help", "--secret=" + secret},
			{group, "-help", completeLink},
		} {
			stdout, stderr, code := runHelpTopicCase(t, args)
			if code != ExitOK || stdout != "" || stderr != groupUsage || strings.Contains(stderr, secret) {
				t.Fatalf("args=%q exit=%d stdout=%q stderr=%q", args, code, stdout, stderr)
			}
			assertArgumentCanariesAbsent(t, stdout, stderr, canaries)
		}
	}
}

func TestHelpVerbSelfFormsAndOptionTerminator(t *testing.T) {
	_, topLevel, _ := runHelpTopicCase(t, []string{"help"})
	for _, args := range [][]string{
		{"help"},
		{"help", "help"},
		{"help", "-h"},
		{"help", "-help"},
		{"help", "--help"},
		{"help", "--"},
		{"help", "--", "help"},
	} {
		stdout, stderr, code := runHelpTopicCase(t, args)
		if code != ExitOK || stdout != "" || stderr != topLevel {
			t.Fatalf("args=%q exit=%d stdout=%q stderr=%q", args, code, stdout, stderr)
		}
	}

	_, getHelp, _ := runHelpTopicCase(t, []string{"get", "--help"})
	if stdout, stderr, code := runHelpTopicCase(t, []string{"help", "--", "get"}); code != ExitOK || stdout != "" || stderr != getHelp {
		t.Fatalf("help -- get: exit=%d stdout=%q stderr=%q", code, stdout, stderr)
	}

	_, relayAddHelp, _ := runHelpTopicCase(t, []string{"relay", "add", "--help"})
	for _, args := range [][]string{
		{"help", "--", "relay", "add"},
		{"help", "relay", "--", "add"},
		{"relay", "help", "--", "add"},
	} {
		if stdout, stderr, code := runHelpTopicCase(t, args); code != ExitOK || stdout != "" || stderr != relayAddHelp {
			t.Fatalf("args=%q exit=%d stdout=%q stderr=%q", args, code, stdout, stderr)
		}
	}

	for _, group := range []string{"relay", "resume", "account", "config", "doctor", "setup"} {
		_, groupUsage, _ := runHelpTopicCase(t, []string{group, "--help"})
		for _, args := range [][]string{
			{group, "help"},
			{group, "help", "help"},
			{group, "help", "--help"},
			{"help", group, "help"},
		} {
			stdout, stderr, code := runHelpTopicCase(t, args)
			if code != ExitOK || stdout != "" || stderr != groupUsage {
				t.Fatalf("args=%q exit=%d stdout=%q stderr=%q", args, code, stdout, stderr)
			}
		}
	}
}

func TestHelpVerbRejectsUnknownTopicsOptionsAndLeafExtraArguments(t *testing.T) {
	t.Run("unknown top-level topics match unknown command", func(t *testing.T) {
		for _, tc := range []struct {
			helpArgs    []string
			commandArgs []string
		}{
			{[]string{"help", "not-a-command"}, []string{"not-a-command"}},
			{[]string{"help", "Share"}, []string{"Share"}},
			{[]string{"help", ""}, []string{""}},
			{[]string{"help", "-"}, []string{"-"}},
			{[]string{"help", "--", "-V"}, []string{"-V"}},
			{[]string{"help", "--", "-h"}, []string{"-h"}},
		} {
			stdout, stderr, code := runHelpTopicCase(t, tc.helpArgs)
			if code != ExitUsage || stdout != "" || !strings.HasPrefix(stderr, "wind: unknown command ") {
				t.Fatalf("args=%q exit=%d stdout=%q stderr=%q", tc.helpArgs, code, stdout, stderr)
			}
			if tc.commandArgs[0] != "-V" && tc.commandArgs[0] != "-h" {
				_, want, wantCode := runHelpTopicCase(t, tc.commandArgs)
				if wantCode != ExitUsage || stderr != want {
					t.Fatalf("args=%q stderr=%q want %q", tc.helpArgs, stderr, want)
				}
			}
		}
	})

	t.Run("unknown nested topics match unknown subcommand", func(t *testing.T) {
		for _, group := range []string{"relay", "resume", "account", "config", "doctor", "setup"} {
			_, want, wantCode := runHelpTopicCase(t, []string{group, "nosuch"})
			if wantCode != ExitUsage {
				t.Fatalf("%s nosuch exit=%d", group, wantCode)
			}
			for _, args := range [][]string{
				{"help", group, "nosuch"},
				{"help", group, "nosuch", "extra"},
				{group, "help", "nosuch"},
				{group, "help", "nosuch", "extra"},
			} {
				stdout, stderr, code := runHelpTopicCase(t, args)
				if code != ExitUsage || stdout != "" || stderr != want {
					t.Fatalf("args=%q exit=%d stdout=%q stderr=%q want %q", args, code, stdout, stderr, want)
				}
			}
		}
	})

	t.Run("unknown options on help fail cleanly", func(t *testing.T) {
		for _, tc := range []struct {
			args       []string
			wantPrefix string
		}{
			{[]string{"help", "-v"}, `help: unknown option "-v"`},
			{[]string{"help", "-V"}, `help: unknown option "-V"`},
			{[]string{"help", "--version"}, `help: unknown option "--version"`},
			{[]string{"help", "--unknown"}, `help: unknown option "--unknown"`},
			{[]string{"relay", "help", "--unknown"}, `relay help: unknown option "--unknown"`},
			{[]string{"resume", "help", "--unknown"}, `resume help: unknown option "--unknown"`},
			{[]string{"account", "help", "--unknown"}, `account help: unknown option "--unknown"`},
			{[]string{"config", "help", "--unknown"}, `config help: unknown option "--unknown"`},
			{[]string{"doctor", "help", "--unknown"}, `doctor help: unknown option "--unknown"`},
			{[]string{"setup", "help", "--unknown"}, `setup help: unknown option "--unknown"`},
		} {
			stdout, stderr, code := runHelpTopicCase(t, tc.args)
			if code != ExitUsage || stdout != "" || !strings.HasPrefix(stderr, tc.wantPrefix) {
				t.Fatalf("args=%q exit=%d stdout=%q stderr=%q want prefix %q", tc.args, code, stdout, stderr, tc.wantPrefix)
			}
		}
	})

	t.Run("extra tokens on leaf commands never execute or echo the trailing token", func(t *testing.T) {
		canaries, completeLink := argumentParsingCanaries(t)
		const rawSecret = "RAWSPLITKEYCANARY987654321"
		for _, tc := range []struct {
			args     []string
			wantText string
		}{
			{[]string{"help", "help", rawSecret}, "help: help has no subcommands"},
			{[]string{"help", "get", completeLink}, "help: get has no subcommands"},
			{[]string{"help", "get", rawSecret}, "help: get has no subcommands"},
			{[]string{"help", "share", rawSecret}, "help: share has no subcommands"},
			{[]string{"help", "s", rawSecret}, "help: s has no subcommands"},
			{[]string{"help", "version", rawSecret}, "help: version has no subcommands"},
			{[]string{"help", "relay", "add", rawSecret}, "relay help: relay add has no subcommands"},
			{[]string{"relay", "help", "add", rawSecret}, "relay help: relay add has no subcommands"},
			{[]string{"help", "relay", "help", rawSecret}, "relay help: help has no subcommands"},
			{[]string{"help", "resume", "retry", completeLink}, "resume help: resume retry has no subcommands"},
			{[]string{"resume", "help", "retry", completeLink}, "resume help: resume retry has no subcommands"},
			{[]string{"help", "resume", "list", rawSecret}, "resume help: resume list has no subcommands"},
			{[]string{"help", "account", "login", rawSecret}, "account help: account login has no subcommands"},
			{[]string{"help", "config", "import", rawSecret}, "config help: config import has no subcommands"},
			{[]string{"help", "doctor", "network", rawSecret}, "doctor help: doctor network has no subcommands"},
			{[]string{"help", "setup", "network", rawSecret}, "setup help: setup network has no subcommands"},
		} {
			stdout, stderr, code := runHelpTopicCase(t, tc.args)
			if code != ExitUsage || stdout != "" || !strings.Contains(stderr, tc.wantText) {
				t.Fatalf("args=%q exit=%d stdout=%q stderr=%q want %q", tc.args, code, stdout, stderr, tc.wantText)
			}
			if strings.Contains(stderr, rawSecret) {
				t.Fatalf("args=%q echoed trailing token: %q", tc.args, stderr)
			}
			assertArgumentCanariesAbsent(t, stdout, stderr, canaries)
		}
	})
}

func TestHelpAndUnknownCommandsRedactCapabilitiesAndAttachedSecrets(t *testing.T) {
	canaries, _ := argumentParsingCanaries(t)
	for _, canary := range canaries {
		for _, args := range [][]string{
			{"help", canary.value},
			{"help", "relay", canary.value},
			{"relay", "help", canary.value},
			{"help", "resume", canary.value},
		} {
			stdout, stderr, code := runHelpTopicCase(t, args)
			if code != ExitUsage || stdout != "" {
				t.Fatalf("args=%q exit=%d stdout=%q stderr=%q", args, code, stdout, stderr)
			}
			assertArgumentCanariesAbsent(t, stdout, stderr, canaries)
		}
	}

	const secret = "ATTACHEDSECRETCANARY0123456789"
	for _, args := range [][]string{
		{"--key=" + secret},
		{"relay", "--access-key=" + secret},
		{"account", "--password-stdin=" + secret},
		{"resume", "--key=" + secret},
		{"config", "--front-url=" + secret},
		{"doctor", "--flag=" + secret},
		{"setup", "--flag=" + secret},
		{"help", "--key=" + secret},
		{"help", "relay", "--access-key=" + secret},
		{"help", "relay", "--", "--access-key=" + secret},
		{"relay", "help", "--access-key=" + secret},
		{"relay", "help", "--", "--access-key=" + secret},
	} {
		stdout, stderr, code := runHelpTopicCase(t, args)
		if code != ExitUsage || stdout != "" || strings.Contains(stderr, secret) {
			t.Fatalf("args=%q exit=%d stdout=%q stderr=%q", args, code, stdout, stderr)
		}
	}
}
