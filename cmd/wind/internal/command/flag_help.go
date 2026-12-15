package command

import (
	"cmp"
	"flag"
	"fmt"
	"reflect"
	"slices"
	"strings"
)

const (
	optionIndent      = "  "
	optionUsageIndent = "        "
)

// helpOption is one user-visible option: every registered spelling that binds
// the same destination, rendered together so "-v" and "--verbose" read as one
// switch rather than two unrelated ones.
type helpOption struct {
	names []string
	flag  *flag.Flag
}

// FlagDefaults renders registered options with the spelling users type and
// parse diagnostics already name: "-o" for single-letter options and "--key"
// otherwise, followed by the same <placeholder> form the command synopses use.
//
// Placeholders follow the flag package convention: the first backquoted word
// in a registration's usage names the value ("download only this catalog
// `path`" renders "--only <path>"). Every value-taking wind option names
// one; without it, flag.UnquoteUsage falls back to Go type names such as
// "string" or "value", which tell users nothing and help tests reject.
// It reads only registration metadata (Name, Usage, DefValue), so help after a
// positional capability cannot reflect that capability back to the terminal.
func FlagDefaults(fs *flag.FlagSet) string {
	if fs == nil {
		return ""
	}
	var help strings.Builder
	for _, option := range collectHelpOptions(fs) {
		writeHelpOption(&help, option)
	}
	return help.String()
}

func collectHelpOptions(fs *flag.FlagSet) []helpOption {
	var options []helpOption
	byDestination := make(map[aliasKey]int)
	fs.VisitAll(func(f *flag.Flag) {
		key, ok := destinationOf(f.Value)
		if ok {
			if index, seen := byDestination[key]; seen && sameHelpEntry(options[index].flag, f) {
				options[index].names = append(options[index].names, f.Name)
				return
			}
			byDestination[key] = len(options)
		}
		options = append(options, helpOption{names: []string{f.Name}, flag: f})
	})
	return options
}

// Spellings share one entry only when the entry would describe each of them
// exactly; a differing usage or default keeps them as separate options.
func sameHelpEntry(first, second *flag.Flag) bool {
	return first.Usage == second.Usage && first.DefValue == second.DefValue
}

type aliasKey struct {
	kind    reflect.Type
	address uintptr
}

// destinationOf identifies standard pointer-backed Values such as BoolVar and
// StringVar. Two registrations writing the same variable are aliases. Values
// that are not pointers (flag.Func, value structs) never merge, because equal
// field contents do not mean equal behavior.
func destinationOf(value flag.Value) (aliasKey, bool) {
	if value == nil {
		return aliasKey{}, false
	}
	reflected := reflect.ValueOf(value)
	if reflected.Kind() != reflect.Pointer || reflected.IsNil() {
		return aliasKey{}, false
	}
	return aliasKey{kind: reflected.Type(), address: reflected.Pointer()}, true
}

func writeHelpOption(help *strings.Builder, option helpOption) {
	placeholder, usage := flag.UnquoteUsage(option.flag)
	names := slices.Clone(option.names)
	// Short spellings lead ("-n, --dry-run"), the order users scan for.
	slices.SortStableFunc(names, func(a, b string) int {
		return cmp.Compare(min(len(a), 2), min(len(b), 2))
	})
	spellings := make([]string, len(names))
	for i, name := range names {
		spellings[i] = formatOptionName(name)
	}
	help.WriteString(optionIndent)
	help.WriteString(strings.Join(spellings, ", "))
	if placeholder != "" {
		help.WriteString(" <" + placeholder + ">")
	}
	help.WriteString("\n" + optionUsageIndent)
	help.WriteString(strings.ReplaceAll(usage, "\n", "\n"+optionUsageIndent))
	if defaultValue, ok := visibleDefault(option.flag); ok {
		help.WriteString(" (default " + defaultValue + ")")
	}
	help.WriteString("\n")
}

// visibleDefault mirrors flag.PrintDefaults: zero defaults are omitted and
// string defaults are quoted so an empty-looking value stays unambiguous.
func visibleDefault(f *flag.Flag) (string, bool) {
	if isZeroDefault(f) {
		return "", false
	}
	if getter, ok := f.Value.(flag.Getter); ok {
		if _, isString := getter.Get().(string); isString {
			return fmt.Sprintf("%q", f.DefValue), true
		}
	}
	return f.DefValue, true
}

func isZeroDefault(f *flag.Flag) (zero bool) {
	if f.DefValue == "" {
		return true
	}
	valueType := reflect.TypeOf(f.Value)
	var fresh reflect.Value
	if valueType.Kind() == reflect.Pointer {
		fresh = reflect.New(valueType.Elem())
	} else {
		fresh = reflect.Zero(valueType)
	}
	// A Value whose String method panics on its zero form cannot report a zero
	// default; show the registered default instead, as flag.PrintDefaults does.
	defer func() {
		if recover() != nil {
			zero = false
		}
	}()
	freshValue, ok := fresh.Interface().(flag.Value)
	return ok && f.DefValue == freshValue.String()
}
