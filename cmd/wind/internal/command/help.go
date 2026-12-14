package command

import "fmt"

type helpTargetKind uint8

const (
	helpTargetGroupUsage helpTargetKind = iota
	helpTargetLeaf
	helpTargetSubgroup
)

// HelpTarget describes how one named command or subcommand answers a "help" verb.
// Use HelpGroupUsage, HelpLeaf, or HelpSubgroup so leaf and subgroup targets
// remain mutually exclusive. The zero value falls back to the group's own usage.
type HelpTarget struct {
	kind     helpTargetKind
	show     func() ExitCode
	subgroup func() HelpGroup
}

// HelpGroupUsage marks a leaf subcommand whose help is its parent group's usage.
func HelpGroupUsage() HelpTarget {
	return HelpTarget{kind: helpTargetGroupUsage}
}

// HelpLeaf marks a leaf command with its own help renderer.
// A nil show falls back to the parent group's usage.
func HelpLeaf(show func() ExitCode) HelpTarget {
	if show == nil {
		return HelpGroupUsage()
	}
	return HelpTarget{kind: helpTargetLeaf, show: show}
}

// HelpSubgroup marks a nested command group that resolves further subcommand topics.
func HelpSubgroup(build func() HelpGroup) HelpTarget {
	if build == nil {
		return HelpGroupUsage()
	}
	return HelpTarget{kind: helpTargetSubgroup, subgroup: build}
}

// HelpGroup resolves "<prefix> help [topic [subtopic...]]" consistently across
// top-level and nested command groups without re-entering command execution.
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
func (group HelpGroup) Resolve(args []string) ExitCode {
	return group.resolve(args, false)
}

// resolve scans options leading-only so trailing help flags on named topics
// (such as "wind help get --help") stay on that topic instead of falling back
// to outer usage, while outer "--" termination propagates to nested groups.
func (group HelpGroup) resolve(args []string, terminated bool) ExitCode {
	args, terminated, showSelf, err := consumeLeadingHelpArgs(args, terminated)
	if err != nil {
		group.writeError(err.Error())
		return ExitUsage
	}
	if showSelf {
		return group.showSelf()
	}

	topic := args[0]
	rest := args[1:]
	if topic == "help" {
		return group.resolveLeaf("help", rest, terminated, group.showSelf)
	}
	if group.Lookup == nil {
		return group.reportUnknown(topic)
	}
	target, ok := group.Lookup(topic)
	if !ok {
		return group.reportUnknown(topic)
	}
	if target.kind == helpTargetSubgroup && target.subgroup != nil {
		return target.subgroup().resolve(rest, terminated)
	}
	return group.resolveLeaf(topic, rest, terminated, target.show)
}

func (group HelpGroup) resolveLeaf(topic string, args []string, terminated bool, show func() ExitCode) ExitCode {
	if len(args) == 0 {
		return group.showLeaf(show)
	}
	if terminated {
		group.writeError(fmt.Sprintf("%s has no subcommands", topic))
		return ExitUsage
	}
	switch {
	case isHelpOption(args[0]), args[0] == "--" && len(args) == 1:
		return group.showLeaf(show)
	case args[0] == "--":
		group.writeError(fmt.Sprintf("%s has no subcommands", topic))
		return ExitUsage
	case isOptionToken(args[0]):
		// A dash-led token after a leaf command (such as "wind help share --split-key")
		// may be a valid option of that command rather than an unknown option of help.
		group.writeError(fmt.Sprintf("unexpected option after %q", topic))
		return ExitUsage
	default:
		group.writeError(fmt.Sprintf("%s has no subcommands", topic))
		return ExitUsage
	}
}

func consumeLeadingHelpArgs(args []string, terminated bool) ([]string, bool, bool, error) {
	if len(args) == 0 {
		return nil, terminated, true, nil
	}
	if !terminated && args[0] == "--" {
		terminated = true
		args = args[1:]
		if len(args) == 0 {
			return nil, terminated, true, nil
		}
	}
	if !terminated && isOptionToken(args[0]) {
		prefix, name, _, _, err := parseOptionHeader(args[0])
		if err != nil {
			return nil, terminated, false, err
		}
		if isHelpOptionName(name) {
			return nil, terminated, true, nil
		}
		return nil, terminated, false, fmt.Errorf("unknown option %q", prefix+RedactToken(name))
	}
	return args, terminated, false, nil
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

func isHelpOption(arg string) bool {
	if !isOptionToken(arg) || arg == "--" {
		return false
	}
	_, name, _, _, err := parseOptionHeader(arg)
	return err == nil && isHelpOptionName(name)
}

func isHelpOptionName(name string) bool {
	return name == "h" || name == "help"
}
