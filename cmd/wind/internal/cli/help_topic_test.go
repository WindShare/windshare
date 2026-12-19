package cli

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/windshare/windshare/cmd/wind/internal/command"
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

	// Walk every node declared on App.rootCommand() automatically so any future
	// subcommand, alias, or leaf help update cannot silently drift between
	// "wind help <path>", "wind <group> help <subcmd>", and "wind <path> --help".
	probe := &App{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}, Stdin: strings.NewReader("")}
	defer probe.closeTerminalOutput()
	root := probe.rootCommand()

	var topics [][]string
	var walk func(node command.Node, prefix []string)
	walk = func(node command.Node, prefix []string) {
		for _, child := range node.Subcommands() {
			names := append([]string{child.Name()}, child.Aliases()...)
			for _, name := range names {
				path := append(slices.Clone(prefix), name)
				topics = append(topics, path)
				if child.IsGroup() {
					walk(child, path)
				}
			}
		}
	}
	walk(root, nil)
	if len(topics) < 20 {
		t.Fatalf("unexpectedly few command topics discovered: %d (%v)", len(topics), topics)
	}

	for _, topic := range topics {
		t.Run("wind help "+strings.Join(topic, " "), func(t *testing.T) {
			equiv := append(slices.Clone(topic), "--help")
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
			if len(topic) >= 2 {
				nestedArgs := append(slices.Clone(topic[:len(topic)-1]), "help", topic[len(topic)-1])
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

func TestHelpVerbRejectsUnknownTopicsAndGroupOptionsAndIgnoresLeafTrailingArgs(t *testing.T) {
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

	t.Run("outer option terminator stays active across nested groups", func(t *testing.T) {
		for _, tc := range []struct {
			args       []string
			wantPrefix string
		}{
			{[]string{"help", "--", "relay", "-h"}, "relay: unknown action \"-h\"\nUsage:\n"},
			{[]string{"help", "--", "relay", "--unknown"}, "relay: unknown action \"--unknown\"\nUsage:\n"},
			{[]string{"help", "--", "relay", "--", "add"}, "relay: unknown action \"--\"\nUsage:\n"},
			{[]string{"help", "--", "relay", "--access-key=SECRET_OUTER_TERM"}, "relay: unknown action \"--access-key=<redacted>\"\nUsage:\n"},
		} {
			stdout, stderr, code := runHelpTopicCase(t, tc.args)
			if code != ExitUsage || stdout != "" || !strings.HasPrefix(stderr, tc.wantPrefix) || strings.Contains(stderr, "SECRET_OUTER_TERM") {
				t.Fatalf("args=%q exit=%d stdout=%q stderr=%q want prefix %q", tc.args, code, stdout, stderr, tc.wantPrefix)
			}
		}
	})

	t.Run("attached values on help flags fail uniformly at root and group execute positions", func(t *testing.T) {
		for _, tc := range []struct {
			args      []string
			wantExact string
		}{
			{[]string{"--help=false"}, "wind: --help does not take a value\n"},
			{[]string{"-h=1"}, "wind: -h does not take a value\n"},
			{[]string{"-help=1"}, "wind: -help does not take a value\n"},
			{[]string{"relay", "--help=false"}, "relay: --help does not take a value\n"},
			{[]string{"account", "-h=1"}, "account: -h does not take a value\n"},
			{[]string{"config", "--help=false"}, "config: --help does not take a value\n"},
			{[]string{"doctor", "--help=false"}, "doctor: --help does not take a value\n"},
			{[]string{"setup", "-help=1"}, "setup: -help does not take a value\n"},
			{[]string{"resume", "--help=false"}, "resume: --help does not take a value\n"},
		} {
			stdout, stderr, code := runHelpTopicCase(t, tc.args)
			if code != ExitUsage || stdout != "" || stderr != tc.wantExact {
				t.Fatalf("args=%q exit=%d stdout=%q stderr=%q want %q", tc.args, code, stdout, stderr, tc.wantExact)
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

	t.Run("unknown and malformed options at group help positions fail cleanly", func(t *testing.T) {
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
			{[]string{"help", "relay", "--unknown"}, "relay help: unknown option \"--unknown\"\n"},
			{[]string{"help", "relay", "--h"}, "relay help: unknown option \"--h\"\n"},
			{[]string{"help", "relay", "--help=false"}, "relay help: --help does not take a value\n"},
			{[]string{"relay", "help", "--help=false"}, "relay help: --help does not take a value\n"},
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

	t.Run("trailing tokens on leaf commands print leaf help without executing or echoing", func(t *testing.T) {
		canaries, completeLink := argumentParsingCanaries(t)
		const rawSecret = "RAWSPLITKEYCANARY987654321"
		for _, tc := range []struct {
			args  []string
			equiv []string
		}{
			{[]string{"help", "help", rawSecret}, []string{"--help"}},
			{[]string{"help", "get", completeLink}, []string{"get", "--help"}},
			{[]string{"help", "get", rawSecret}, []string{"get", "--help"}},
			{[]string{"help", "get", "--key=" + rawSecret}, []string{"get", "--help"}},
			{[]string{"help", "get", "--help=" + rawSecret}, []string{"get", "--help"}},
			{[]string{"help", "get", "--h"}, []string{"get", "--help"}},
			{[]string{"help", "get", "--", "--key=" + rawSecret}, []string{"get", "--help"}},
			{[]string{"help", "--", "get", "--help"}, []string{"get", "--help"}},
			{[]string{"help", "share", "--split-key"}, []string{"share", "--help"}},
			{[]string{"help", "share", rawSecret}, []string{"share", "--help"}},
			{[]string{"help", "s", rawSecret}, []string{"s", "--help"}},
			{[]string{"help", "version", rawSecret}, []string{"version", "--help"}},
			{[]string{"help", "relay", "add", "--no-browser", rawSecret}, []string{"relay", "add", "--help"}},
			{[]string{"relay", "help", "add", "--no-browser", "--access-key=" + rawSecret}, []string{"relay", "add", "--help"}},
			{[]string{"help", "relay", "help", rawSecret}, []string{"relay", "--help"}},
			{[]string{"help", "resume", "retry", completeLink}, []string{"resume", "retry", "--help"}},
			{[]string{"resume", "help", "retry", completeLink}, []string{"resume", "retry", "--help"}},
			{[]string{"help", "resume", "list", rawSecret}, []string{"resume", "--help"}},
			{[]string{"help", "account", "login", rawSecret}, []string{"account", "--help"}},
			{[]string{"help", "config", "import", rawSecret}, []string{"config", "--help"}},
			{[]string{"help", "doctor", "network", "--json", rawSecret}, []string{"doctor", "--help"}},
			{[]string{"help", "setup", "network", rawSecret}, []string{"setup", "--help"}},
		} {
			_, want, wantCode := runHelpTopicCase(t, tc.equiv)
			stdout, stderr, code := runHelpTopicCase(t, tc.args)
			if code != ExitOK || wantCode != ExitOK || stdout != "" || stderr != want {
				t.Fatalf("args=%q exit=%d stdout=%q stderr=%q want %q", tc.args, code, stdout, stderr, want)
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
		{"help", "relay", "--access-key=" + secret},
		{"help", "relay", "--help=" + secret},
		{"help", "relay", "--", "--access-key=" + secret},
		{"help", "--", "relay", "--access-key=" + secret},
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
