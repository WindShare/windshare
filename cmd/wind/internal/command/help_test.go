package command

import (
	"strings"
	"testing"
)

func TestHelpGroupResolve(t *testing.T) {
	run := func(args HelpArgs) (string, ExitCode) {
		var out []string
		write := func(line string) { out = append(out, line) }

		child := HelpGroup{
			Label:     "group help",
			WriteSelf: func() { write("group-self") },
			Lookup: func(topic string) (HelpTarget, bool) {
				switch topic {
				case "sub":
					return HelpTarget{Show: func() ExitCode { write("group-sub"); return ExitOK }}, true
				case "shared":
					return HelpTarget{}, true
				default:
					return HelpTarget{}, false
				}
			},
			Unknown: func(topic string) {
				write("group: unknown " + RedactCommandToken(topic))
			},
			WriteError: write,
		}

		root := HelpGroup{
			Label:     "help",
			WriteSelf: func() { write("root-self") },
			Lookup: func(topic string) (HelpTarget, bool) {
				switch topic {
				case "leaf":
					return HelpTarget{Show: func() ExitCode { write("leaf-help"); return ExitOK }}, true
				case "defaultleaf":
					return HelpTarget{}, true
				case "group":
					return HelpTarget{Subhelp: child.Resolve}, true
				default:
					return HelpTarget{}, false
				}
			},
			Unknown: func(topic string) {
				write("root: unknown " + RedactCommandToken(topic))
			},
			WriteError: write,
		}

		code := root.Resolve(args)
		return strings.Join(out, "\n"), code
	}

	const secret = "SECRET_CANARY_9911"

	tests := []struct {
		name     string
		args     HelpArgs
		wantCode ExitCode
		wantOut  string
	}{
		// Self help forms.
		{"empty", HelpArgs{}, ExitOK, "root-self"},
		{"short help flag", HelpArgs{Args: []string{"-h"}}, ExitOK, "root-self"},
		{"single-dash help flag", HelpArgs{Args: []string{"-help"}}, ExitOK, "root-self"},
		{"long help flag", HelpArgs{Args: []string{"--help"}}, ExitOK, "root-self"},
		{"leading help flag ignores trailing secret", HelpArgs{Args: []string{"-h", "--key=" + secret}}, ExitOK, "root-self"},
		{"bare terminator", HelpArgs{Args: []string{"--"}}, ExitOK, "root-self"},
		{"help topic", HelpArgs{Args: []string{"help"}}, ExitOK, "root-self"},
		{"terminated help topic", HelpArgs{Args: []string{"--", "help"}}, ExitOK, "root-self"},
		{"help topic with trailing help flag", HelpArgs{Args: []string{"help", "--help", secret}}, ExitOK, "root-self"},
		{"help topic with bare terminator", HelpArgs{Args: []string{"help", "--"}}, ExitOK, "root-self"},

		// Leaf forms.
		{"leaf", HelpArgs{Args: []string{"leaf"}}, ExitOK, "leaf-help"},
		{"terminated leaf", HelpArgs{Args: []string{"--", "leaf"}}, ExitOK, "leaf-help"},
		{"leaf with trailing help flag stays on leaf", HelpArgs{Args: []string{"leaf", "--help"}}, ExitOK, "leaf-help"},
		{"leaf with trailing -h ignores secret", HelpArgs{Args: []string{"leaf", "-h", secret}}, ExitOK, "leaf-help"},
		{"leaf with bare terminator", HelpArgs{Args: []string{"leaf", "--"}}, ExitOK, "leaf-help"},
		{"leaf without Show falls back to group usage", HelpArgs{Args: []string{"defaultleaf"}}, ExitOK, "root-self"},

		// Nested group delegation.
		{"group", HelpArgs{Args: []string{"group"}}, ExitOK, "group-self"},
		{"group with trailing --help stays on group", HelpArgs{Args: []string{"group", "--help"}}, ExitOK, "group-self"},
		{"group with bare terminator", HelpArgs{Args: []string{"group", "--"}}, ExitOK, "group-self"},
		{"group help self", HelpArgs{Args: []string{"group", "help"}}, ExitOK, "group-self"},
		{"group sub", HelpArgs{Args: []string{"group", "sub"}}, ExitOK, "group-sub"},
		{"group sub with trailing --help stays on sub", HelpArgs{Args: []string{"group", "sub", "--help"}}, ExitOK, "group-sub"},
		{"group -- sub", HelpArgs{Args: []string{"group", "--", "sub"}}, ExitOK, "group-sub"},
		{"group shared leaf uses group self", HelpArgs{Args: []string{"group", "shared"}}, ExitOK, "group-self"},
		{"group unknown option attributes to child label", HelpArgs{Args: []string{"group", "--unknown"}}, ExitUsage, `group help: unknown option "--unknown"`},
		{"group unknown topic with trailing --help still fails", HelpArgs{Args: []string{"group", "nosuch", "--help"}}, ExitUsage, "group: unknown nosuch"},

		// Outer "--" propagates Terminated so child cannot reinterpret "--" or flags.
		{"outer terminator keeps child -- literal", HelpArgs{Args: []string{"--", "group", "--", "sub"}}, ExitUsage, "group: unknown --"},
		{"outer terminator keeps child --help literal", HelpArgs{Args: []string{"--", "group", "--help"}}, ExitUsage, "group: unknown --help"},
		{"outer terminator keeps leaf --help literal", HelpArgs{Args: []string{"--", "leaf", "--help"}}, ExitUsage, "help: leaf has no subcommands"},
		{"outer terminator keeps help --help literal", HelpArgs{Args: []string{"--", "help", "--help"}}, ExitUsage, "help: help has no subcommands"},
		{"outer terminator redacts attached secret in unknown", HelpArgs{Args: []string{"--", "group", "--key=" + secret}}, ExitUsage, "group: unknown --key=<redacted>"},

		// Leading option errors and secret redaction.
		{"unknown short option", HelpArgs{Args: []string{"-v"}}, ExitUsage, `help: unknown option "-v"`},
		{"unknown double-dash short h", HelpArgs{Args: []string{"--h"}}, ExitUsage, `help: unknown option "--h"`},
		{"help flag with value rejected without echoing secret", HelpArgs{Args: []string{"--help=" + secret}}, ExitUsage, "help: --help does not take a value"},
		{"short help flag with value rejected without echoing secret", HelpArgs{Args: []string{"-h=" + secret}}, ExitUsage, "help: -h does not take a value"},
		{"unknown option drops attached secret", HelpArgs{Args: []string{"--key=" + secret}}, ExitUsage, `help: unknown option "--key"`},
		{"malformed triple dash drops attached secret", HelpArgs{Args: []string{"---bad=" + secret}}, ExitUsage, `help: invalid option syntax "---bad="`},
		{"malformed equals drops attached secret", HelpArgs{Args: []string{"--=" + secret}}, ExitUsage, `help: invalid option syntax "--="`},

		// Unknown topics & extra leaf tokens.
		{"empty topic", HelpArgs{Args: []string{""}}, ExitUsage, "root: unknown "},
		{"single dash topic", HelpArgs{Args: []string{"-"}}, ExitUsage, "root: unknown -"},
		{"unknown topic with trailing --help fails", HelpArgs{Args: []string{"nosuch", "--help"}}, ExitUsage, "root: unknown nosuch"},
		{"terminated -h is unknown topic", HelpArgs{Args: []string{"--", "-h"}}, ExitUsage, "root: unknown -h"},
		{"help extra arg never echoes secret", HelpArgs{Args: []string{"help", secret}}, ExitUsage, "help: help has no subcommands"},
		{"help unknown option", HelpArgs{Args: []string{"help", "--bad=" + secret}}, ExitUsage, `help: unknown option "--bad"`},
		{"leaf extra arg never echoes secret", HelpArgs{Args: []string{"leaf", secret}}, ExitUsage, "help: leaf has no subcommands"},
		{"leaf trailing option drops secret", HelpArgs{Args: []string{"leaf", "--key=" + secret}}, ExitUsage, `help: unknown option "--key"`},
		{"leaf terminated trailing option never echoes secret", HelpArgs{Args: []string{"leaf", "--", "--key=" + secret}}, ExitUsage, "help: leaf has no subcommands"},
		{"group sub extra arg", HelpArgs{Args: []string{"group", "sub", secret}}, ExitUsage, "group help: sub has no subcommands"},
		{"group help extra arg", HelpArgs{Args: []string{"group", "help", secret}}, ExitUsage, "group help: help has no subcommands"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotOut, gotCode := run(tc.args)
			if gotCode != tc.wantCode || gotOut != tc.wantOut {
				t.Fatalf("args=%+v got (%d, %q), want (%d, %q)", tc.args, gotCode, gotOut, tc.wantCode, tc.wantOut)
			}
			if strings.Contains(gotOut, secret) {
				t.Fatalf("args=%+v leaked secret in %q", tc.args, gotOut)
			}
		})
	}

	// Zero-value HelpGroup must handle every branch without panicking.
	if code := (HelpGroup{}).Resolve(HelpArgs{}); code != ExitOK {
		t.Fatalf("zero HelpGroup self exit=%d", code)
	}
	if code := (HelpGroup{}).Resolve(HelpArgs{Args: []string{"nosuch"}}); code != ExitUsage {
		t.Fatalf("zero HelpGroup unknown exit=%d", code)
	}
	if code := (HelpGroup{}).Resolve(HelpArgs{Args: []string{"--bad"}}); code != ExitUsage {
		t.Fatalf("zero HelpGroup option exit=%d", code)
	}
}
