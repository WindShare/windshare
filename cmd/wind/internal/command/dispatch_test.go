package command

import (
	"context"
	"strings"
	"testing"
)

func TestNodeExecuteDispatchesSubcommandsAliasesFlagsAndEmptyArgs(t *testing.T) {
	const secret = "EXEC_SECRET_CANARY_8822"
	var out recordedLines
	var calls []string

	root := Node{
		Output: &out,
		Usage:  func() { out.WriteLines("root-usage") },
		Subcommands: []Node{
			{
				Name:    "share",
				Aliases: []string{"s"},
				Run: func(_ context.Context, args []string) ExitCode {
					calls = append(calls, "share:"+strings.Join(args, ","))
					return ExitOK
				},
				Help: func() ExitCode {
					out.WriteLines("share-help")
					return ExitOK
				},
			},
			{
				Name:        "account",
				UnknownNoun: "action",
				Output:      &out,
				Usage:       func() { out.WriteLines("account-usage") },
				OnEmpty: func(context.Context) ExitCode {
					calls = append(calls, "account:default-status")
					return ExitOK
				},
				Subcommands: []Node{
					{
						Name: "status",
						Run: func(_ context.Context, args []string) ExitCode {
							calls = append(calls, "account-status:"+strings.Join(args, ","))
							return ExitOK
						},
					},
				},
			},
			{
				Name:        "doctor",
				UnknownNoun: "target",
				Output:      &out,
				Usage:       func() { out.WriteLines("doctor-usage") },
				Subcommands: []Node{
					{
						Name: "network",
						Run: func(_ context.Context, args []string) ExitCode {
							calls = append(calls, "doctor-network:"+strings.Join(args, ","))
							return ExitOK
						},
					},
				},
			},
		},
	}

	tests := []struct {
		name      string
		args      []string
		wantCode  ExitCode
		wantOut   string
		wantCalls string
	}{
		{"empty root prints usage", nil, ExitUsage, "root-usage", ""},
		{"leading help flag prints usage and ignores secret", []string{"-h", "--key=" + secret}, ExitOK, "root-usage", ""},
		{"single-dash help flag", []string{"-help", "share"}, ExitOK, "root-usage", ""},
		{"long help flag", []string{"--help", "share"}, ExitOK, "root-usage", ""},
		{"primary command name", []string{"share", "a.txt"}, ExitOK, "", "share:a.txt"},
		{"command alias", []string{"s", "b.txt"}, ExitOK, "", "share:b.txt"},
		{"help verb on alias", []string{"help", "s", secret}, ExitOK, "share-help", ""},
		{"group custom OnEmpty", []string{"account"}, ExitOK, "", "account:default-status"},
		{"group help flag", []string{"account", "--help", secret}, ExitOK, "account-usage", ""},
		{"group nested action", []string{"account", "status", "--json"}, ExitOK, "", "account-status:--json"},
		{"group unknown action redacts secret", []string{"account", "--token=" + secret}, ExitUsage, "account: unknown action \"--token=<redacted>\"\naccount-usage", ""},
		{"group unknown target", []string{"doctor", "firewall"}, ExitUsage, "doctor: unknown target \"firewall\"\ndoctor-usage", ""},
		{"root unknown command redacts secret", []string{"--key=" + secret}, ExitUsage, "wind: unknown command \"--key=<redacted>\"\nroot-usage", ""},
		{"root help verb on nested group", []string{"help", "doctor", "network", "--json"}, ExitOK, "doctor-usage", ""},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			out.lines = nil
			calls = nil
			gotCode := root.Execute(context.Background(), tc.args)
			gotOut := out.String()
			gotCalls := strings.Join(calls, ";")
			if gotCode != tc.wantCode || gotOut != tc.wantOut || gotCalls != tc.wantCalls {
				t.Fatalf("args=%q got (%d, %q, calls=%q), want (%d, %q, calls=%q)",
					tc.args, gotCode, gotOut, gotCalls, tc.wantCode, tc.wantOut, tc.wantCalls)
			}
			if strings.Contains(gotOut, secret) {
				t.Fatalf("args=%q leaked secret in %q", tc.args, gotOut)
			}
		})
	}

	// Direct leaf execution and zero-value safety must not panic.
	if code := (Node{}).Execute(context.Background(), nil); code != ExitFailure {
		t.Fatalf("zero leaf Execute exit=%d, want %d", code, ExitFailure)
	}
	if code := (Node{}).ResolveHelp([]string{"anything"}); code != ExitOK {
		t.Fatalf("zero leaf ResolveHelp exit=%d, want %d", code, ExitOK)
	}
	leafOut := &recordedLines{}
	leaf := Node{
		Name: "leaf",
		Help: func() ExitCode { leafOut.WriteLines("direct-leaf-help"); return ExitOK },
		Run: func(_ context.Context, args []string) ExitCode {
			leafOut.WriteLines("run:" + strings.Join(args, ","))
			return ExitOK
		},
	}
	if code := leaf.Execute(context.Background(), []string{"x"}); code != ExitOK || leafOut.String() != "run:x" {
		t.Fatalf("direct leaf Execute got (%d, %q)", code, leafOut.String())
	}
	leafOut.lines = nil
	if code := leaf.ResolveHelp([]string{"--ignored", secret}); code != ExitOK || leafOut.String() != "direct-leaf-help" {
		t.Fatalf("direct leaf ResolveHelp got (%d, %q)", code, leafOut.String())
	}
}

func TestNodeResolveHelpMatchesGroupEquivalenceAndPermissiveLeafSemantics(t *testing.T) {
	const secret = "SECRET_CANARY_9911"

	buildTree := func(out *recordedLines, executed *bool) Node {
		group := Node{
			Name:        "group",
			UnknownNoun: "action",
			Output:      out,
			Usage:       func() { out.WriteLines("group-self") },
			Subcommands: []Node{
				{
					Name: "sub",
					Run:  func(context.Context, []string) ExitCode { *executed = true; return ExitFailure },
					Help: func() ExitCode { out.WriteLines("group-sub"); return ExitOK },
				},
				{
					Name: "shared",
					Run:  func(context.Context, []string) ExitCode { *executed = true; return ExitFailure },
				},
			},
		}
		return Node{
			Output: out,
			Usage:  func() { out.WriteLines("root-self") },
			Subcommands: []Node{
				{
					Name:    "leaf",
					Aliases: []string{"l"},
					Run:     func(context.Context, []string) ExitCode { *executed = true; return ExitFailure },
					Help:    func() ExitCode { out.WriteLines("leaf-help"); return ExitOK },
				},
				{
					Name: "defaultleaf",
					Run:  func(context.Context, []string) ExitCode { *executed = true; return ExitFailure },
				},
				group,
			},
		}
	}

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
		{"help topic ignores trailing args and secrets", []string{"help", secret, "--bad=" + secret}, ExitOK, "root-self"},
		{"help topic with trailing help flag", []string{"help", "--help", secret}, ExitOK, "root-self"},
		{"help topic with bare terminator", []string{"help", "--"}, ExitOK, "root-self"},

		// Leaf forms ignore all trailing args without execution or echo (Decision 1A).
		{"leaf", []string{"leaf"}, ExitOK, "leaf-help"},
		{"leaf alias", []string{"l"}, ExitOK, "leaf-help"},
		{"terminated leaf", []string{"--", "leaf"}, ExitOK, "leaf-help"},
		{"leaf with trailing help flag", []string{"leaf", "--help"}, ExitOK, "leaf-help"},
		{"leaf with trailing secret positional", []string{"leaf", secret}, ExitOK, "leaf-help"},
		{"leaf with trailing option secret", []string{"leaf", "--key=" + secret}, ExitOK, "leaf-help"},
		{"leaf with trailing --h", []string{"leaf", "--h"}, ExitOK, "leaf-help"},
		{"leaf with trailing --help=secret", []string{"leaf", "--help=" + secret}, ExitOK, "leaf-help"},
		{"leaf with trailing malformed option", []string{"leaf", "---bad=" + secret}, ExitOK, "leaf-help"},
		{"leaf with bare terminator", []string{"leaf", "--"}, ExitOK, "leaf-help"},
		{"leaf with terminated secret", []string{"leaf", "--", "--key=" + secret}, ExitOK, "leaf-help"},
		{"leaf without Help falls back to group usage", []string{"defaultleaf", secret}, ExitOK, "root-self"},

		// Nested group delegation.
		{"group", []string{"group"}, ExitOK, "group-self"},
		{"group with trailing --help stays on group", []string{"group", "--help"}, ExitOK, "group-self"},
		{"group with bare terminator", []string{"group", "--"}, ExitOK, "group-self"},
		{"group help self", []string{"group", "help"}, ExitOK, "group-self"},
		{"group help extra ignores secret", []string{"group", "help", secret}, ExitOK, "group-self"},
		{"group sub", []string{"group", "sub"}, ExitOK, "group-sub"},
		{"group sub ignores trailing option and secret", []string{"group", "sub", "--opt=" + secret, secret}, ExitOK, "group-sub"},
		{"group -- sub", []string{"group", "--", "sub"}, ExitOK, "group-sub"},
		{"group shared leaf uses group self", []string{"group", "shared", secret}, ExitOK, "group-self"},
		{"group unknown option attributes to child label", []string{"group", "--unknown"}, ExitUsage, `group help: unknown option "--unknown"`},
		{"group --h fails", []string{"group", "--h"}, ExitUsage, `group help: unknown option "--h"`},
		{"group --help=secret fails without echo", []string{"group", "--help=" + secret}, ExitUsage, "group help: --help does not take a value"},
		{"group unknown topic with trailing --help still fails", []string{"group", "nosuch", "--help"}, ExitUsage, "group: unknown action \"nosuch\"\ngroup-self"},
		{"group terminated unknown option redacts secret", []string{"group", "--", "--key=" + secret}, ExitUsage, "group: unknown action \"--key=<redacted>\"\ngroup-self"},

		// Leading option errors at group positions and secret redaction (Decision 2A).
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

		// Unknown topics and single-level "--" literal lookup.
		{"empty topic", []string{""}, ExitUsage, "wind: unknown command \"\"\nroot-self"},
		{"single dash topic", []string{"-"}, ExitUsage, "wind: unknown command \"-\"\nroot-self"},
		{"unknown topic with trailing --help fails", []string{"nosuch", "--help"}, ExitUsage, "wind: unknown command \"nosuch\"\nroot-self"},
		{"terminated -h is unknown topic", []string{"--", "-h"}, ExitUsage, "wind: unknown command \"-h\"\nroot-self"},
		{"terminated attached secret is redacted", []string{"--", "--key=" + secret}, ExitUsage, "wind: unknown command \"--key=<redacted>\"\nroot-self"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var out recordedLines
			executed := false
			root := buildTree(&out, &executed)
			gotCode := root.ResolveHelp(tc.args)
			gotOut := out.String()
			if executed {
				t.Fatalf("args=%q unexpectedly invoked leaf Run during ResolveHelp", tc.args)
			}
			if gotCode != tc.wantCode || gotOut != tc.wantOut {
				t.Fatalf("args=%q got (%d, %q), want (%d, %q)", tc.args, gotCode, gotOut, tc.wantCode, tc.wantOut)
			}
			if strings.Contains(gotOut, secret) {
				t.Fatalf("args=%q leaked secret in %q", tc.args, gotOut)
			}
		})
	}
}
