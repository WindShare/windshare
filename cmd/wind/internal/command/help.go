package command

import "fmt"

// HelpArgs carries the unparsed arguments following a "help" verb together with
// whether an enclosing parser already consumed "--" (so remaining tokens must
// stay positional and never be reinterpreted as options).
type HelpArgs struct {
	Args       []string
	Terminated bool
}

// HelpTarget describes how one named command or subcommand answers a "help" verb.
// A target is either a nested command group (Subhelp != nil) or a leaf command
// (Subhelp == nil). When a leaf's Show is nil, HelpGroup falls back to its own
// WriteSelf usage.
type HelpTarget struct {
	Show    func() ExitCode
	Subhelp func(HelpArgs) ExitCode
}

// HelpGroup resolves "<prefix> help [topic [subtopic...]]" consistently across
// top-level and nested command groups without re-encoding arguments into fake
// argv or re-entering command execution entrypoints.
type HelpGroup struct {
	// Label prefixes help-verb diagnostics (for example "help" or "relay help").
	Label string
	// WriteSelf writes this group's own usage text.
	WriteSelf func()
	// Lookup resolves one topic name to its HelpTarget, sharing the command's
	// dispatch table so help routing cannot drift from execution.
	Lookup func(topic string) (HelpTarget, bool)
	// Unknown reports an unrecognized topic in the group's normal unknown-command
	// format (using RedactCommandToken and group usage).
	Unknown func(topic string)
	// WriteError writes one formatted help-verb diagnostic line.
	WriteError func(message string)
}

// Resolve answers a "help" verb invocation for this command group.
//
// Option scanning is intentionally leading-only (not interleaved): "help" has
// no flags of its own, so scanning flags after a topic would intercept
// "help <cmd> --help" as outer help and misattribute child options to the
// outer group.
func (group HelpGroup) Resolve(input HelpArgs) ExitCode {
	next, self, err := consumeLeadingHelpArgs(input)
	if err != nil {
		group.writeError(err.Error())
		return ExitUsage
	}
	if self {
		return group.showSelf()
	}

	topic := next.Args[0]
	rest := HelpArgs{Args: next.Args[1:], Terminated: next.Terminated}
	if topic == "help" {
		return group.resolveLeaf("help", rest, group.showSelf)
	}
	if group.Lookup == nil {
		return group.reportUnknown(topic)
	}
	target, ok := group.Lookup(topic)
	if !ok {
		return group.reportUnknown(topic)
	}
	if target.Subhelp != nil {
		return target.Subhelp(rest)
	}
	return group.resolveLeaf(topic, rest, target.Show)
}

func (group HelpGroup) resolveLeaf(topic string, rest HelpArgs, show func() ExitCode) ExitCode {
	_, self, err := consumeLeadingHelpArgs(rest)
	if err != nil {
		group.writeError(err.Error())
		return ExitUsage
	}
	if self {
		return group.showLeaf(show)
	}
	group.writeError(fmt.Sprintf("%s has no subcommands", topic))
	return ExitUsage
}

func consumeLeadingHelpArgs(input HelpArgs) (HelpArgs, bool, error) {
	args := input.Args
	terminated := input.Terminated

	if len(args) == 0 {
		return HelpArgs{}, true, nil
	}
	if !terminated && IsHelpFlag(args[0]) {
		return HelpArgs{}, true, nil
	}
	if !terminated && args[0] == "--" {
		terminated = true
		args = args[1:]
		if len(args) == 0 {
			return HelpArgs{}, true, nil
		}
	}
	if !terminated && isOptionToken(args[0]) {
		return HelpArgs{}, false, helpOptionError(args[0])
	}
	return HelpArgs{Args: args, Terminated: terminated}, false, nil
}

func (group HelpGroup) showSelf() ExitCode {
	if group.WriteSelf != nil {
		group.WriteSelf()
	}
	return ExitOK
}

func (group HelpGroup) showLeaf(show func() ExitCode) ExitCode {
	if show != nil {
		return show()
	}
	return group.showSelf()
}

func (group HelpGroup) reportUnknown(topic string) ExitCode {
	if group.Unknown != nil {
		group.Unknown(topic)
	}
	return ExitUsage
}

func (group HelpGroup) writeError(detail string) {
	if group.WriteError == nil {
		return
	}
	if group.Label == "" {
		group.WriteError(detail)
		return
	}
	group.WriteError(group.Label + ": " + detail)
}

func isOptionToken(arg string) bool {
	return len(arg) >= 2 && arg[0] == '-'
}

func helpOptionError(arg string) error {
	prefix, name, _, hasValue, err := parseOptionHeader(arg)
	if err != nil {
		return err
	}
	if hasValue && IsHelpFlag(prefix+name) {
		return fmt.Errorf("%s does not take a value", prefix+name)
	}
	return fmt.Errorf("unknown option %q", prefix+RedactToken(name))
}
