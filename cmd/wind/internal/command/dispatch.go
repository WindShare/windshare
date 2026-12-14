package command

import (
	"context"
	"errors"
	"slices"
)

const (
	helpVerb           = "help"
	defaultUnknownNoun = "command"
	optionTerminator   = "--"
)

// Node declares one CLI command or command group. A single Node tree drives
// both normal execution (Execute) and help-verb routing (ResolveHelp), so
// executable subcommands and help topics cannot drift apart.
//
// A Node with Subcommands acts as a command group; otherwise it acts as a leaf.
type Node struct {
	// Name is the primary command token (for example "relay" or "share").
	// The root command leaves Name empty.
	Name string
	// Aliases lists additional tokens accepted for this command (for example "s").
	Aliases []string
	// UnknownNoun names the missing child kind ("command", "action", or "target").
	// Defaults to "command" when empty.
	UnknownNoun string
	// Output receives dispatch and help-verb diagnostics.
	Output LineOutput
	// Usage writes this group's usage text.
	Usage func()
	// OnEmpty handles a group invocation with zero arguments.
	// When nil, Execute writes Usage and returns ExitUsage.
	OnEmpty func(context.Context) ExitCode
	// Run executes a leaf command with the remaining arguments.
	Run func(context.Context, []string) ExitCode
	// Help renders dedicated help for a leaf command. When nil on a leaf,
	// parent group help falls back to the parent group's Usage.
	Help func() ExitCode
	// Subcommands lists child commands or nested groups.
	Subcommands []Node
}

// Execute dispatches a command invocation through this node tree.
func (n Node) Execute(ctx context.Context, args []string) ExitCode {
	if !n.isGroup() {
		if n.Run != nil {
			return n.Run(ctx, args)
		}
		return ExitFailure
	}
	if len(args) == 0 {
		if n.OnEmpty != nil {
			return n.OnEmpty(ctx)
		}
		n.writeUsage()
		return ExitUsage
	}
	if IsHelpFlag(args[0]) {
		n.writeUsage()
		return ExitOK
	}
	if args[0] == helpVerb {
		return n.ResolveHelp(args[1:])
	}
	child, ok := n.lookup(args[0])
	if !ok {
		return n.reportUnknown(args[0])
	}
	return child.Execute(ctx, args[1:])
}

// ResolveHelp resolves "<group> help [topic [subtopic...]]" against the same
// Subcommands tree used by Execute so "wind help <group> ..." and
// "wind <group> help ..." stay strictly equivalent.
//
// Option tokens are validated only at command-group positions. Once a known
// leaf command is reached, all trailing arguments are ignored without execution
// or echo so prefixing a historical command with "help" (such as
// "wind help get <link>" or "wind help share --split-key") safely shows help
// without leaking credentials.
func (n Node) ResolveHelp(args []string) ExitCode {
	if !n.isGroup() {
		if n.Help != nil {
			return n.Help()
		}
		n.writeUsage()
		return ExitOK
	}
	if len(args) == 0 {
		n.writeUsage()
		return ExitOK
	}
	if args[0] == optionTerminator {
		args = args[1:]
		if len(args) == 0 {
			n.writeUsage()
			return ExitOK
		}
		return n.resolveHelpTopic(args[0], args[1:])
	}
	if isOptionToken(args[0]) {
		prefix, name, _, hasValue, err := parseOptionHeader(args[0])
		if err == nil {
			err = classifyUnregisteredOption(prefix, name, hasValue)
			if errors.Is(err, ErrHelp) {
				n.writeUsage()
				return ExitOK
			}
		}
		n.writeHelpError(err.Error())
		return ExitUsage
	}
	return n.resolveHelpTopic(args[0], args[1:])
}

func (n Node) resolveHelpTopic(topic string, rest []string) ExitCode {
	if topic == helpVerb {
		n.writeUsage()
		return ExitOK
	}
	child, ok := n.lookup(topic)
	if !ok {
		return n.reportUnknown(topic)
	}
	if child.isGroup() {
		return child.ResolveHelp(rest)
	}
	if child.Help != nil {
		return child.Help()
	}
	n.writeUsage()
	return ExitOK
}

func (n Node) isGroup() bool {
	return len(n.Subcommands) > 0
}

func (n Node) matches(token string) bool {
	return (n.Name != "" && token == n.Name) || slices.Contains(n.Aliases, token)
}

func (n Node) lookup(token string) (Node, bool) {
	for _, child := range n.Subcommands {
		if child.matches(token) {
			return child, true
		}
	}
	return Node{}, false
}

func (n Node) writeUsage() {
	if n.Usage != nil {
		n.Usage()
	}
}

func (n Node) reportUnknown(token string) ExitCode {
	label := n.Name
	if label == "" {
		label = Name
	}
	noun := n.UnknownNoun
	if noun == "" {
		noun = defaultUnknownNoun
	}
	WriteLinef(n.Output, "%s: unknown %s %q", label, noun, RedactCommandToken(token))
	n.writeUsage()
	return ExitUsage
}

func (n Node) writeHelpError(detail string) {
	label := helpVerb
	if n.Name != "" {
		label = n.Name + " " + helpVerb
	}
	WriteLinef(n.Output, "%s: %s", label, detail)
}

func isOptionToken(arg string) bool {
	return len(arg) >= 2 && arg[0] == '-' && arg != optionTerminator
}
