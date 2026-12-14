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

	root := Group(GroupSpec{
		Output: &out,
		Usage:  func() { out.WriteLines("root-usage") },
		Subcommands: []Node{
			Leaf(LeafSpec{
				Name:    "share",
				Aliases: []string{"s"},
				Run: func(_ context.Context, args []string) ExitCode {
					calls = append(calls, "share:"+strings.Join(args, ","))
					return ExitOK
				},
				Help: func() { out.WriteLines("share-help") },
			}),
			Group(GroupSpec{
				Name:        "account",
				UnknownNoun: "action",
				Output:      &out,
				Usage:       func() { out.WriteLines("account-usage") },
				OnEmpty: func(context.Context) ExitCode {
					calls = append(calls, "account:default-status")
					return ExitOK
				},
				Subcommands: []Node{
					Leaf(LeafSpec{
						Name: "status",
						Run: func(_ context.Context, args []string) ExitCode {
							calls = append(calls, "account-status:"+strings.Join(args, ","))
							return ExitOK
						},
					}),
				},
			}),
			Group(GroupSpec{
				Name:        "doctor",
				UnknownNoun: "target",
				Output:      &out,
				Usage:       func() { out.WriteLines("doctor-usage") },
				Subcommands: []Node{
					Leaf(LeafSpec{
						Name: "network",
						Run: func(_ context.Context, args []string) ExitCode {
							calls = append(calls, "doctor-network:"+strings.Join(args, ","))
							return ExitOK
						},
					}),
				},
			}),
		},
	})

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
		{"root --help=false rejects attached value cleanly", []string{"--help=false"}, ExitUsage, "wind: --help does not take a value", ""},
		{"root -h=secret rejects attached value without echo", []string{"-h=" + secret}, ExitUsage, "wind: -h does not take a value", ""},
		{"root -help=secret rejects attached value without echo", []string{"-help=" + secret}, ExitUsage, "wind: -help does not take a value", ""},
		{"root --h stays unknown command", []string{"--h"}, ExitUsage, "wind: unknown command \"--h\"\nroot-usage", ""},
		{"root --h=secret redacts secret", []string{"--h=" + secret}, ExitUsage, "wind: unknown command \"--h=<redacted>\"\nroot-usage", ""},
		{"primary command name", []string{"share", "a.txt"}, ExitOK, "", "share:a.txt"},
		{"command alias", []string{"s", "b.txt"}, ExitOK, "", "share:b.txt"},
		{"help verb on alias", []string{"help", "s", secret}, ExitOK, "share-help", ""},
		{"group custom OnEmpty", []string{"account"}, ExitOK, "", "account:default-status"},
		{"group help flag", []string{"account", "--help", secret}, ExitOK, "account-usage", ""},
		{"group --help=false rejects attached value cleanly", []string{"account", "--help=false"}, ExitUsage, "account: --help does not take a value", ""},
		{"group -h=secret rejects attached value without echo", []string{"doctor", "-h=" + secret}, ExitUsage, "doctor: -h does not take a value", ""},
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

	// Direct leaf execution, empty group, immutability, and zero-value safety.
	if code := (Node{}).Execute(context.Background(), nil); code != ExitFailure {
		t.Fatalf("zero leaf Execute exit=%d, want %d", code, ExitFailure)
	}
	if code := (Node{}).ResolveHelp([]string{"anything"}); code != ExitOK {
		t.Fatalf("zero leaf ResolveHelp exit=%d, want %d", code, ExitOK)
	}
	emptyGroupOut := &recordedLines{}
	emptyGroup := Group(GroupSpec{
		Name:   "empty",
		Output: emptyGroupOut,
		Usage:  func() { emptyGroupOut.WriteLines("empty-usage") },
	})
	if !emptyGroup.IsGroup() || emptyGroup.Name() != "empty" {
		t.Fatalf("empty group metadata = (%t, %q)", emptyGroup.IsGroup(), emptyGroup.Name())
	}
	if code := emptyGroup.Execute(context.Background(), nil); code != ExitUsage || emptyGroupOut.String() != "empty-usage" {
		t.Fatalf("empty group Execute got (%d, %q)", code, emptyGroupOut.String())
	}

	aliases := []string{"l"}
	leafOut := &recordedLines{}
	leaf := Leaf(LeafSpec{
		Name:    "leaf",
		Aliases: aliases,
		Help:    func() { leafOut.WriteLines("direct-leaf-help") },
		Run: func(_ context.Context, args []string) ExitCode {
			leafOut.WriteLines("run:" + strings.Join(args, ","))
			return ExitOK
		},
	})
	aliases[0] = "mutated"
	if got := leaf.Aliases(); len(got) != 1 || got[0] != "l" {
		t.Fatalf("Leaf did not clone aliases: %q", got)
	}
	if code := leaf.Execute(context.Background(), []string{"x"}); code != ExitOK || leafOut.String() != "run:x" {
		t.Fatalf("direct leaf Execute got (%d, %q)", code, leafOut.String())
	}
	leafOut.lines = nil
	if code := leaf.ResolveHelp([]string{"--ignored", secret}); code != ExitOK || leafOut.String() != "direct-leaf-help" {
		t.Fatalf("direct leaf ResolveHelp got (%d, %q)", code, leafOut.String())
	}

	children := root.Subcommands()
	if len(children) != 3 {
		t.Fatalf("root Subcommands len=%d, want 3", len(children))
	}
	children[0] = Node{}
	if root.Subcommands()[0].Name() != "share" {
		t.Fatal("mutating returned Subcommands slice affected Node")
	}
}

func TestNodeResolveHelpMatchesGroupEquivalenceAndPermissiveLeafSemantics(t *testing.T) {
	const secret = "SECRET_CANARY_9911"

	buildTree := func(out *recordedLines, executed *bool) Node {
		group := Group(GroupSpec{
			Name:        "group",
			UnknownNoun: "action",
			Output:      out,
			Usage:       func() { out.WriteLines("group-self") },
			Subcommands: []Node{
				Leaf(LeafSpec{
					Name: "sub",
					Run:  func(context.Context, []string) ExitCode { *executed = true; return ExitFailure },
					Help: func() { out.WriteLines("group-sub") },
				}),
				Leaf(LeafSpec{
					Name: "shared",
					Run:  func(context.Context, []string) ExitCode { *executed = true; return ExitFailure },
				}),
			},
		})
		return Group(GroupSpec{
			Output: out,
			Usage:  func() { out.WriteLines("root-self") },
			Subcommands: []Node{
				Leaf(LeafSpec{
					Name:    "leaf",
					Aliases: []string{"l"},
					Run:     func(context.Context, []string) ExitCode { *executed = true; return ExitFailure },
					Help:    func() { out.WriteLines("leaf-help") },
				}),
				Leaf(LeafSpec{
					Name: "defaultleaf",
					Run:  func(context.Context, []string) ExitCode { *executed = true; return ExitFailure },
				}),
				group,
			},
		})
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

		// Outer "--" stays terminated across nested groups.
		{"terminated group self", []string{"--", "group"}, ExitOK, "group-self"},
		{"terminated group sub", []string{"--", "group", "sub", "--opt=" + secret}, ExitOK, "group-sub"},
		{"terminated group treats -h as unknown action", []string{"--", "group", "-h"}, ExitUsage, "group: unknown action \"-h\"\ngroup-self"},
		{"terminated group treats --unknown as unknown action", []string{"--", "group", "--unknown"}, ExitUsage, "group: unknown action \"--unknown\"\ngroup-self"},
		{"terminated group treats second -- as literal unknown action", []string{"--", "group", "--", "sub"}, ExitUsage, "group: unknown action \"--\"\ngroup-self"},
		{"terminated group redacts attached secret as unknown action", []string{"--", "group", "--key=" + secret}, ExitUsage, "group: unknown action \"--key=<redacted>\"\ngroup-self"},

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

		// Unknown topics and terminated literal lookups.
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
