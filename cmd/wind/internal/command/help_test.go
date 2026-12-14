package command

import (
	"strings"
	"testing"
)

func TestHelpGroupResolve(t *testing.T) {
	run := func(args []string) (string, ExitCode) {
		var out []string
		write := func(line string) { out = append(out, line) }

		child := func() HelpGroup {
			return HelpGroup{
				Label:     "group help",
				WriteSelf: func() { write("group-self") },
				Lookup: func(topic string) (HelpTarget, bool) {
					switch topic {
					case "sub":
						return HelpLeaf(func() ExitCode { write("group-sub"); return ExitOK }), true
					case "shared":
						return HelpGroupUsage(), true
					default:
						return HelpTarget{}, false
					}
				},
				Unknown: func(topic string) {
					write("group: unknown " + RedactCommandToken(topic))
				},
				WriteError: write,
			}
		}

		root := HelpGroup{
			Label:     "help",
			WriteSelf: func() { write("root-self") },
			Lookup: func(topic string) (HelpTarget, bool) {
				switch topic {
				case "leaf":
					return HelpLeaf(func() ExitCode { write("leaf-help"); return ExitOK }), true
				case "defaultleaf":
					return HelpGroupUsage(), true
				case "group":
					return HelpSubgroup(child), true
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
		args     []string
		wantCode ExitCode
		wantOut  string
	}{
		// Self help forms.
		{"empty", nil, ExitOK, "root-self"},
		{"short help flag", []string{"-h"}, ExitOK, "root-self"},
		{"single-dash help flag", []string{"-help"}, ExitOK, "root-self"},
		{"long help flag", []string{"--help"}, ExitOK, "root-self"},
		{"leading help flag ignores trailing secret", []string{"-h", "--key=" + secret}, ExitOK, "root-self"},
		{"bare terminator", []string{"--"}, ExitOK, "root-self"},
		{"help topic", []string{"help"}, ExitOK, "root-self"},
		{"terminated help topic", []string{"--", "help"}, ExitOK, "root-self"},
		{"help topic with trailing help flag", []string{"help", "--help", secret}, ExitOK, "root-self"},
		{"help topic with bare terminator", []string{"help", "--"}, ExitOK, "root-self"},

		// Leaf forms.
		{"leaf", []string{"leaf"}, ExitOK, "leaf-help"},
		{"terminated leaf", []string{"--", "leaf"}, ExitOK, "leaf-help"},
		{"leaf with trailing help flag stays on leaf", []string{"leaf", "--help"}, ExitOK, "leaf-help"},
		{"leaf with trailing -h ignores secret", []string{"leaf", "-h", secret}, ExitOK, "leaf-help"},
		{"leaf with bare terminator", []string{"leaf", "--"}, ExitOK, "leaf-help"},
		{"leaf without Show falls back to group usage", []string{"defaultleaf"}, ExitOK, "root-self"},

		// Nested group delegation.
		{"group", []string{"group"}, ExitOK, "group-self"},
		{"group with trailing --help stays on group", []string{"group", "--help"}, ExitOK, "group-self"},
		{"group with bare terminator", []string{"group", "--"}, ExitOK, "group-self"},
		{"group help self", []string{"group", "help"}, ExitOK, "group-self"},
		{"group sub", []string{"group", "sub"}, ExitOK, "group-sub"},
		{"group sub with trailing --help stays on sub", []string{"group", "sub", "--help"}, ExitOK, "group-sub"},
		{"group -- sub", []string{"group", "--", "sub"}, ExitOK, "group-sub"},
		{"group shared leaf uses group self", []string{"group", "shared"}, ExitOK, "group-self"},
		{"group unknown option attributes to child label", []string{"group", "--unknown"}, ExitUsage, `group help: unknown option "--unknown"`},
		{"group unknown topic with trailing --help still fails", []string{"group", "nosuch", "--help"}, ExitUsage, "group: unknown nosuch"},

		// Outer "--" propagates termination so child cannot reinterpret "--" or flags.
		{"outer terminator keeps child -- literal", []string{"--", "group", "--", "sub"}, ExitUsage, "group: unknown --"},
		{"outer terminator keeps child --help literal", []string{"--", "group", "--help"}, ExitUsage, "group: unknown --help"},
		{"outer terminator keeps leaf --help literal", []string{"--", "leaf", "--help"}, ExitUsage, "help: leaf has no subcommands"},
		{"outer terminator keeps help --help literal", []string{"--", "help", "--help"}, ExitUsage, "help: help has no subcommands"},
		{"outer terminator redacts attached secret in unknown", []string{"--", "group", "--key=" + secret}, ExitUsage, "group: unknown --key=<redacted>"},

		// Leading option errors and secret redaction.
		{"unknown short option", []string{"-v"}, ExitUsage, `help: unknown option "-v"`},
		{"unknown option drops attached secret", []string{"--key=" + secret}, ExitUsage, `help: unknown option "--key"`},
		{"double-dash short help is unknown", []string{"--h"}, ExitUsage, `help: unknown option "--h"`},
		{"double-dash short help drops attached secret", []string{"--h=" + secret}, ExitUsage, `help: unknown option "--h"`},
		{"long help with value drops secret", []string{"--help=" + secret}, ExitUsage, "help: --help does not take a value"},
		{"long help with false fails", []string{"--help=false"}, ExitUsage, "help: --help does not take a value"},
		{"single-dash help with value drops secret", []string{"-help=" + secret}, ExitUsage, "help: -help does not take a value"},
		{"short help with value drops secret", []string{"-h=" + secret}, ExitUsage, "help: -h does not take a value"},
		{"malformed triple dash drops attached secret", []string{"---bad=" + secret}, ExitUsage, `help: invalid option syntax "---bad="`},
		{"malformed equals drops attached secret", []string{"--=" + secret}, ExitUsage, `help: invalid option syntax "--="`},

		// Unknown topics, extra leaf tokens, and trailing options on leaves.
		{"empty topic", []string{""}, ExitUsage, "root: unknown "},
		{"single dash topic", []string{"-"}, ExitUsage, "root: unknown -"},
		{"unknown topic with trailing --help fails", []string{"nosuch", "--help"}, ExitUsage, "root: unknown nosuch"},
		{"terminated -h is unknown topic", []string{"--", "-h"}, ExitUsage, "root: unknown -h"},
		{"help extra arg never echoes secret", []string{"help", secret}, ExitUsage, "help: help has no subcommands"},
		{"help trailing option never echoes secret", []string{"help", "--bad=" + secret}, ExitUsage, `help: unexpected option after "help"`},
		{"leaf extra arg never echoes secret", []string{"leaf", secret}, ExitUsage, "help: leaf has no subcommands"},
		{"leaf trailing option never echoes secret", []string{"leaf", "--key=" + secret}, ExitUsage, `help: unexpected option after "leaf"`},
		{"leaf trailing --h fails", []string{"leaf", "--h"}, ExitUsage, `help: unexpected option after "leaf"`},
		{"leaf trailing --help=value drops secret", []string{"leaf", "--help=" + secret}, ExitUsage, `help: unexpected option after "leaf"`},
		{"leaf trailing -h=value drops secret", []string{"leaf", "-h=" + secret}, ExitUsage, `help: unexpected option after "leaf"`},
		{"leaf trailing malformed option never echoes secret", []string{"leaf", "---bad=" + secret}, ExitUsage, `help: unexpected option after "leaf"`},
		{"leaf terminated trailing option never echoes secret", []string{"leaf", "--", "--key=" + secret}, ExitUsage, "help: leaf has no subcommands"},
		{"group sub extra arg", []string{"group", "sub", secret}, ExitUsage, "group help: sub has no subcommands"},
		{"group sub trailing option", []string{"group", "sub", "--opt=" + secret}, ExitUsage, `group help: unexpected option after "sub"`},
		{"group help extra arg", []string{"group", "help", secret}, ExitUsage, "group help: help has no subcommands"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotOut, gotCode := run(tc.args)
			if gotCode != tc.wantCode || gotOut != tc.wantOut {
				t.Fatalf("args=%q got (%d, %q), want (%d, %q)", tc.args, gotCode, gotOut, tc.wantCode, tc.wantOut)
			}
			if strings.Contains(gotOut, secret) {
				t.Fatalf("args=%q leaked secret in %q", tc.args, gotOut)
			}
		})
	}

	// Zero-value HelpGroup and nil constructors must stay safe without panicking.
	if code := (HelpGroup{}).Resolve(nil); code != ExitOK {
		t.Fatalf("zero HelpGroup self exit=%d", code)
	}
	if code := (HelpGroup{}).Resolve([]string{"nosuch"}); code != ExitUsage {
		t.Fatalf("zero HelpGroup unknown exit=%d", code)
	}
	if code := (HelpGroup{}).Resolve([]string{"--bad"}); code != ExitUsage {
		t.Fatalf("zero HelpGroup option exit=%d", code)
	}
	if HelpLeaf(nil).kind != helpTargetGroupUsage || HelpSubgroup(nil).kind != helpTargetGroupUsage {
		t.Fatal("nil HelpTarget constructors did not fall back to group usage")
	}
}
