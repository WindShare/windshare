package command

import (
	"flag"
	"io"
	"slices"
	"strconv"
	"strings"
)

// Option describes one argument across all its spellings. A placeholder is
// independent of the usage text so labels like <key-string> need not appear
// verbatim in a sentence.
type Option struct {
	Name        string
	Aliases     []string
	Placeholder string // Omit for switches. Value options use the synopsis label without angle brackets.
	Usage       string // Description for detailed help. Compact command groups use Syntax only.
}

type registeredOption struct {
	Option
	defaultText   string
	optionalValue bool
}

// OptionalValue distinguishes a bare option (prompt) from an explicitly
// empty value. Its contents never become a help default.
type OptionalValue struct {
	Value    string
	Supplied bool
	seen     bool
}

func (*OptionalValue) String() string { return "" }

func (v *OptionalValue) Set(value string) error {
	v.Value, v.Supplied, v.seen = value, true, true
	return nil
}

// FlagSet keeps parsed values private. Both help entry points must see the
// same metadata even if a capability or a key was parsed before --help.
type FlagSet struct {
	parser  *flag.FlagSet
	options []registeredOption
}

func NewFlagSet(name string) *FlagSet {
	// All diagnostics go through LineOutput, including parse failures.
	parser := flag.NewFlagSet(name, flag.ContinueOnError)
	parser.SetOutput(io.Discard)
	parser.Usage = func() {}
	return &FlagSet{parser: parser}
}

func (fs *FlagSet) Name() string { return fs.parser.Name() }

func (fs *FlagSet) BoolVar(target *bool, initial bool, opt Option) {
	fs.parser.BoolVar(target, opt.Name, initial, opt.Usage)
	var def string
	if initial {
		def = strconv.FormatBool(initial)
	}
	fs.register(opt, def)
}

func (fs *FlagSet) StringVar(target *string, initial string, opt Option) {
	fs.parser.StringVar(target, opt.Name, initial, opt.Usage)
	var def string
	if initial != "" {
		def = strconv.Quote(initial)
	}
	fs.register(opt, def)
}

func (fs *FlagSet) Func(opt Option, set func(string) error) {
	fs.parser.Func(opt.Name, opt.Usage, set)
	fs.register(opt, "")
}

func (fs *FlagSet) Var(value flag.Value, opt Option) {
	fs.parser.Var(value, opt.Name, opt.Usage)
	// A custom value owns its default representation. The flag package
	// already captured it at registration, before any Set calls.
	fs.register(opt, fs.parser.Lookup(opt.Name).DefValue)
}

func (fs *FlagSet) register(opt Option, defaultText string) {
	// Like duplicate names, mismatched arity is a registration bug. Reject it
	// before a command can advertise syntax its parser will not accept.
	value := fs.parser.Lookup(opt.Name).Value
	if isSwitch(value) {
		if opt.Placeholder != "" {
			panic(formatOptionName(opt.Name) + ": a switch cannot have a placeholder")
		}
	} else if opt.Placeholder == "" || strings.ContainsAny(opt.Placeholder, " <>\t\r\n") {
		panic(formatOptionName(opt.Name) + ": expected a bare value placeholder")
	}
	opt.Aliases = slices.Clone(opt.Aliases)
	for _, alias := range opt.Aliases {
		fs.parser.Var(value, alias, opt.Usage)
	}
	_, optional := value.(*OptionalValue)
	fs.options = append(fs.options, registeredOption{Option: opt, defaultText: defaultText, optionalValue: optional})
}

func (opt Option) matches(name string) bool {
	return opt.Name == name || slices.Contains(opt.Aliases, name)
}

// WasSet distinguishes an explicitly empty argument from an omitted one,
// regardless of which spelling was used.
func (fs *FlagSet) WasSet(name string) bool {
	for _, opt := range fs.options {
		if opt.matches(name) {
			var present bool
			fs.parser.Visit(func(f *flag.Flag) { present = present || opt.matches(f.Name) })
			return present
		}
	}
	return false
}
