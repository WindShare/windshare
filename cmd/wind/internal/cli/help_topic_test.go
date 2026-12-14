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

func TestHelpVerbTrailingHelpFlagStaysOnNamedTopic(t *testing.T) {
	const secret = "TRAILINGHELPSECRET98765"
	cases := []struct {
		args  []string
		equiv []string
	}{
		{[]string{"help", "get", "--help"}, []string{"get", "--help"}},
		{[]string{"help", "get", "-h", secret}, []string{"get", "--help"}},
		{[]string{"help", "get", "--"}, []string{"get", "--help"}},
		{[]string{"help", "share", "--help"}, []string{"share", "--help"}},
		{[]string{"help", "relay", "--help"}, []string{"relay", "--help"}},
		{[]string{"help", "relay", "-h", secret}, []string{"relay", "--help"}},
		{[]string{"help", "relay", "--"}, []string{"relay", "--help"}},
		{[]string{"help", "relay", "add", "--help"}, []string{"relay", "add", "--help"}},
		{[]string{"help", "relay", "add", "-h", secret}, []string{"relay", "add", "--help"}},
		{[]string{"help", "relay", "add", "--"}, []string{"relay", "add", "--help"}},
		{[]string{"relay", "help", "add", "--help"}, []string{"relay", "add", "--help"}},
		{[]string{"help", "resume", "retry", "--help"}, []string{"resume", "retry", "--help"}},
		{[]string{"resume", "help", "retry", "--help"}, []string{"resume", "retry", "--help"}},
	}
	for _, tc := range cases {
		_, want, wantCode := runHelpTopicCase(t, tc.equiv)
		stdout, stderr, code := runHelpTopicCase(t, tc.args)
		if code != ExitOK || wantCode != ExitOK || stdout != "" || stderr != want {
			t.Fatalf("args=%q exit=%d stdout=%q stderr=%q want %q", tc.args, code, stdout, stderr, want)
		}
		if strings.Contains(stderr, secret) {
			t.Fatalf("args=%q echoed secret: %q", tc.args, stderr)
		}
	}

	// Trailing --help on an unknown topic must still reject the unknown topic.
	_, unknownCmd, _ := runHelpTopicCase(t, []string{"nosuch"})
	if stdout, stderr, code := runHelpTopicCase(t, []string{"help", "nosuch", "--help"}); code != ExitUsage || stdout != "" || stderr != unknownCmd {
		t.Fatalf("help nosuch --help: exit=%d stdout=%q stderr=%q want %q", code, stdout, stderr, unknownCmd)
	}
	_, unknownRelay, _ := runHelpTopicCase(t, []string{"relay", "nosuch"})
	for _, args := range [][]string{{"help", "relay", "nosuch", "--help"}, {"relay", "help", "nosuch", "--help"}} {
		if stdout, stderr, code := runHelpTopicCase(t, args); code != ExitUsage || stdout != "" || stderr != unknownRelay {
			t.Fatalf("args=%q exit=%d stdout=%q stderr=%q want %q", args, code, stdout, stderr, unknownRelay)
		}
	}
}

func TestHelpVerbGroupEquivalence(t *testing.T) {
	const secret = "EQUIVSECRETCANARY4242"
	restCases := [][]string{
		nil,
		{"--help"},
		{"-h", secret},
		{"--"},
		{"help"},
		{"help", "extra"},
		{"--unknown"},
		{"--h"},
		{"--help=" + secret},
		{"nosuch"},
		{"nosuch", "--help"},
		{"--", "--key=" + secret},
	}
	for _, group := range []string{"relay", "resume", "account", "config", "doctor", "setup"} {
		for _, rest := range restCases {
			topArgs := append([]string{"help", group}, rest...)
			nestedArgs := append([]string{group, "help"}, rest...)
			topOut, topErr, topCode := runHelpTopicCase(t, topArgs)
			nestedOut, nestedErr, nestedCode := runHelpTopicCase(t, nestedArgs)
			if topCode != nestedCode || topOut != nestedOut || topErr != nestedErr {
				t.Fatalf("mismatch between %q (%d, %q) and %q (%d, %q)", topArgs, topCode, topErr, nestedArgs, nestedCode, nestedErr)
			}
			if strings.Contains(topErr, secret) {
				t.Fatalf("args=%q leaked secret: %q", topArgs, topErr)
			}
		}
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
		{"help", "help", "--help"},
		{"help", "help", "--"},
		{"help", "-h"},
		{"help", "-help"},
		{"help", "--help"},
		{"help", "-h", "extra"},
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

	// An outer "--" already terminated option scanning, so an inner "--" is a literal unknown action.
	_, unknownDashDash, _ := runHelpTopicCase(t, []string{"relay", "--"})
	if stdout, stderr, code := runHelpTopicCase(t, []string{"help", "--", "relay", "--", "add"}); code != ExitUsage || stdout != "" || stderr != unknownDashDash {
		t.Fatalf("help -- relay -- add: exit=%d stdout=%q stderr=%q want %q", code, stdout, stderr, unknownDashDash)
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

	t.Run("unknown and malformed options on help fail cleanly", func(t *testing.T) {
		for _, tc := range []struct {
			args      []string
			wantExact string
		}{
			{[]string{"help", "-v"}, "help: unknown option \"-v\"\n"},
			{[]string{"help", "-V"}, "help: unknown option \"-V\"\n"},
			{[]string{"help", "--version"}, "help: unknown option \"--version\"\n"},
			{[]string{"help", "--unknown"}, "help: unknown option \"--unknown\"\n"},
			{[]string{"help", "--h"}, "help: unknown option \"--h\"\n"},
			{[]string{"help", "--help=false"}, "help: --help does not take a value\n"},
			{[]string{"help", "-h=1"}, "help: -h does not take a value\n"},
			{[]string{"help", "-help=1"}, "help: -help does not take a value\n"},
			{[]string{"help", "share", "--split-key"}, "help: unexpected option after \"share\"\n"},
			{[]string{"help", "get", "--h"}, "help: unexpected option after \"get\"\n"},
			{[]string{"help", "get", "--help=false"}, "help: unexpected option after \"get\"\n"},
			{[]string{"help", "relay", "--unknown"}, "relay help: unknown option \"--unknown\"\n"},
			{[]string{"help", "relay", "--h"}, "relay help: unknown option \"--h\"\n"},
			{[]string{"help", "relay", "--help=false"}, "relay help: --help does not take a value\n"},
			{[]string{"relay", "help", "--help=false"}, "relay help: --help does not take a value\n"},
			{[]string{"help", "relay", "add", "--no-browser"}, "relay help: unexpected option after \"add\"\n"},
			{[]string{"relay", "help", "add", "--no-browser"}, "relay help: unexpected option after \"add\"\n"},
			{[]string{"help", "doctor", "network", "--json"}, "doctor help: unexpected option after \"network\"\n"},
			{[]string{"relay", "help", "--unknown"}, "relay help: unknown option \"--unknown\"\n"},
			{[]string{"resume", "help", "--unknown"}, "resume help: unknown option \"--unknown\"\n"},
			{[]string{"account", "help", "--unknown"}, "account help: unknown option \"--unknown\"\n"},
			{[]string{"config", "help", "--unknown"}, "config help: unknown option \"--unknown\"\n"},
			{[]string{"doctor", "help", "--unknown"}, "doctor help: unknown option \"--unknown\"\n"},
			{[]string{"setup", "help", "--unknown"}, "setup help: unknown option \"--unknown\"\n"},
		} {
			stdout, stderr, code := runHelpTopicCase(t, tc.args)
			if code != ExitUsage || stdout != "" || stderr != tc.wantExact {
				t.Fatalf("args=%q exit=%d stdout=%q stderr=%q want %q", tc.args, code, stdout, stderr, tc.wantExact)
			}
		}
	})

	t.Run("extra tokens on leaf commands never execute or echo the trailing token", func(t *testing.T) {
		canaries, completeLink := argumentParsingCanaries(t)
		const rawSecret = "RAWSPLITKEYCANARY987654321"
		for _, tc := range []struct {
			args      []string
			wantExact string
		}{
			{[]string{"help", "help", rawSecret}, "help: help has no subcommands\n"},
			{[]string{"help", "get", completeLink}, "help: get has no subcommands\n"},
			{[]string{"help", "get", rawSecret}, "help: get has no subcommands\n"},
			{[]string{"help", "--", "get", "--help"}, "help: get has no subcommands\n"},
			{[]string{"help", "share", rawSecret}, "help: share has no subcommands\n"},
			{[]string{"help", "s", rawSecret}, "help: s has no subcommands\n"},
			{[]string{"help", "version", rawSecret}, "help: version has no subcommands\n"},
			{[]string{"help", "relay", "add", rawSecret}, "relay help: add has no subcommands\n"},
			{[]string{"relay", "help", "add", rawSecret}, "relay help: add has no subcommands\n"},
			{[]string{"help", "relay", "help", rawSecret}, "relay help: help has no subcommands\n"},
			{[]string{"help", "resume", "retry", completeLink}, "resume help: retry has no subcommands\n"},
			{[]string{"resume", "help", "retry", completeLink}, "resume help: retry has no subcommands\n"},
			{[]string{"help", "resume", "list", rawSecret}, "resume help: list has no subcommands\n"},
			{[]string{"help", "account", "login", rawSecret}, "account help: login has no subcommands\n"},
			{[]string{"help", "config", "import", rawSecret}, "config help: import has no subcommands\n"},
			{[]string{"help", "doctor", "network", rawSecret}, "doctor help: network has no subcommands\n"},
			{[]string{"help", "setup", "network", rawSecret}, "setup help: network has no subcommands\n"},
		} {
			stdout, stderr, code := runHelpTopicCase(t, tc.args)
			if code != ExitUsage || stdout != "" || stderr != tc.wantExact {
				t.Fatalf("args=%q exit=%d stdout=%q stderr=%q want %q", tc.args, code, stdout, stderr, tc.wantExact)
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
		{"--help=" + secret},
		{"relay", "--access-key=" + secret},
		{"account", "--password-stdin=" + secret},
		{"resume", "--key=" + secret},
		{"config", "--front-url=" + secret},
		{"doctor", "--flag=" + secret},
		{"setup", "--flag=" + secret},
		{"help", "--key=" + secret},
		{"help", "--h=" + secret},
		{"help", "--help=" + secret},
		{"help", "-h=" + secret},
		{"help", "-help=" + secret},
		{"help", "get", "--key=" + secret},
		{"help", "get", "--help=" + secret},
		{"help", "get", "--", "--key=" + secret},
		{"help", "relay", "--access-key=" + secret},
		{"help", "relay", "--help=" + secret},
		{"help", "relay", "--", "--access-key=" + secret},
		{"help", "--", "relay", "--access-key=" + secret},
		{"help", "relay", "add", "--access-key=" + secret},
		{"relay", "help", "--access-key=" + secret},
		{"relay", "help", "--help=" + secret},
		{"relay", "help", "--", "--access-key=" + secret},
		{"share", "--h=" + secret},
		{"share", "--help=" + secret},
		{"share", "-h=" + secret},
		{"get", "--help=" + secret},
		{"relay", "add", "--help=" + secret},
	} {
		stdout, stderr, code := runHelpTopicCase(t, args)
		if code != ExitUsage || stdout != "" || strings.Contains(stderr, secret) {
			t.Fatalf("args=%q exit=%d stdout=%q stderr=%q", args, code, stdout, stderr)
		}
	}
}
