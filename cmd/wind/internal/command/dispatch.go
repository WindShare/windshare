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

// GroupSpec configures a command group Node that dispatches to child commands
// or nested groups and answers both help flags and the "help" verb.
type GroupSpec struct {
	// Name is the primary command token (for example "relay").
	// The root command leaves Name empty.
	Name string
	// Aliases lists additional tokens accepted for this command group.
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
	// Subcommands lists child commands or nested groups.
	Subcommands []Node
}

// LeafSpec configures an executable leaf command Node.
type LeafSpec struct {
	// Name is the primary command token (for example "share" or "add").
	Name string
	// Aliases lists additional tokens accepted for this command (for example "s").
	Aliases []string
	// Run executes the leaf command with the remaining arguments.
	Run func(context.Context, []string) ExitCode
	// Help renders dedicated help for this leaf command. When nil, parent group
	// help falls back to the parent group's Usage.
	Help func()
}

// Node is an immutable CLI command group or executable leaf built with Group or
// Leaf. A single Node tree drives both Execute and ResolveHelp so executable
// subcommands and help topics cannot drift apart.
type Node struct {
	group       bool
	name        string
	aliases     []string
	unknownNoun string
	output      LineOutput
	usage       func()
	onEmpty     func(context.Context) ExitCode
	run         func(context.Context, []string) ExitCode
	help        func()
	subcommands []Node
}

// Group constructs a command-group Node from spec.
func Group(spec GroupSpec) Node {
	return Node{
		group:       true,
		name:        spec.Name,
		aliases:     slices.Clone(spec.Aliases),
		unknownNoun: spec.UnknownNoun,
		output:      spec.Output,
		usage:       spec.Usage,
		onEmpty:     spec.OnEmpty,
		subcommands: slices.Clone(spec.Subcommands),
	}
}

// Leaf constructs an executable leaf command Node from spec.
func Leaf(spec LeafSpec) Node {
	return Node{
		name:    spec.Name,
		aliases: slices.Clone(spec.Aliases),
		run:     spec.Run,
		help:    spec.Help,
	}
}

// Name returns the primary command token (empty for the root command).
func (n Node) Name() string {
	return n.name
}

// Aliases returns a copy of this node's accepted alias tokens.
func (n Node) Aliases() []string {
	return slices.Clone(n.aliases)
}

// IsGroup reports whether this node was constructed as a command group.
func (n Node) IsGroup() bool {
	return n.group
}

// Subcommands returns a copy of this group's child command nodes.
func (n Node) Subcommands() []Node {
	return slices.Clone(n.subcommands)
}

// Execute dispatches a command invocation through this node tree.
func (n Node) Execute(ctx context.Context, args []string) ExitCode {
	if !n.group {
		if n.run != nil {
			return n.run(ctx, args)
		}
		return ExitFailure
	}
	if len(args) == 0 {
		if n.onEmpty != nil {
			return n.onEmpty(ctx)
		}
		n.writeUsage()
		return ExitUsage
	}
	if IsHelpFlag(args[0]) {
		n.writeUsage()
		return ExitOK
	}
	if detail, ok := helpFlagValueError(args[0]); ok {
		WriteLinef(n.output, "%s: %s", n.label(), detail)
		return ExitUsage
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
// Option tokens are validated only at command-group positions prior to "--".
// Once "--" is seen, option parsing remains terminated across nested groups.
// Once a known leaf command is reached, all trailing arguments are ignored
// without execution or echo so prefixing a historical command with "help"
// (such as "wind help get <link>" or "wind help share --split-key") safely
// shows help without leaking credentials.
func (n Node) ResolveHelp(args []string) ExitCode {
	return n.resolveHelp(args, false)
}

func (n Node) resolveHelp(args []string, terminated bool) ExitCode {
	if !n.group {
		if n.help != nil {
			n.help()
		}
		return ExitOK
	}
	if len(args) == 0 {
		n.writeUsage()
		return ExitOK
	}
	if terminated {
		return n.resolveHelpTopic(args[0], args[1:], true)
	}
	if args[0] == optionTerminator {
		args = args[1:]
		if len(args) == 0 {
			n.writeUsage()
			return ExitOK
		}
		return n.resolveHelpTopic(args[0], args[1:], true)
	}
	if isOptionToken(args[0]) {
		return n.resolveHelpOption(args[0])
	}
	return n.resolveHelpTopic(args[0], args[1:], false)
}

func (n Node) resolveHelpOption(arg string) ExitCode {
	prefix, name, _, hasValue, err := parseOptionHeader(arg)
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

func (n Node) resolveHelpTopic(topic string, rest []string, terminated bool) ExitCode {
	if topic == helpVerb {
		n.writeUsage()
		return ExitOK
	}
	child, ok := n.lookup(topic)
	if !ok {
		return n.reportUnknown(topic)
	}
	if child.group {
		return child.resolveHelp(rest, terminated)
	}
	if child.help != nil {
		child.help()
		return ExitOK
	}
	n.writeUsage()
	return ExitOK
}

func (n Node) matches(token string) bool {
	return (n.name != "" && token == n.name) || slices.Contains(n.aliases, token)
}

func (n Node) lookup(token string) (Node, bool) {
	for _, child := range n.subcommands {
		if child.matches(token) {
			return child, true
		}
	}
	return Node{}, false
}

func (n Node) label() string {
	if n.name == "" {
		return Name
	}
	return n.name
}

func (n Node) writeUsage() {
	if n.usage != nil {
		n.usage()
	}
}

func (n Node) reportUnknown(token string) ExitCode {
	noun := n.unknownNoun
	if noun == "" {
		noun = defaultUnknownNoun
	}
	WriteLinef(n.output, "%s: unknown %s %q", n.label(), noun, RedactCommandToken(token))
	n.writeUsage()
	return ExitUsage
}

func (n Node) writeHelpError(detail string) {
	label := helpVerb
	if n.name != "" {
		label = n.name + " " + helpVerb
	}
	WriteLinef(n.output, "%s: %s", label, detail)
}

func isOptionToken(arg string) bool {
	return len(arg) >= 2 && arg[0] == '-' && arg != optionTerminator
}

// helpFlagValueError reports a clean diagnostic when a standard help flag
// (-h, -help, --help) receives an attached "=value" at a command-group
// position, matching leaf FlagSet and help-verb errors without echoing the
// value or printing usage.
func helpFlagValueError(arg string) (string, bool) {
	if !isOptionToken(arg) {
		return "", false
	}
	prefix, name, _, hasValue, err := parseOptionHeader(arg)
	if err != nil || !hasValue || !IsHelpFlag(prefix+name) {
		return "", false
	}
	return classifyUnregisteredOption(prefix, name, true).Error(), true
}
