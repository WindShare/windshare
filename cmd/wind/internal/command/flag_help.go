package command

import (
	"fmt"
	"slices"
	"strings"
)

const (
	optionIndent      = "  "
	optionUsageIndent = "        "
)

func WriteFlagHelp(output LineOutput, fs *FlagSet, synopsis string) {
	var help strings.Builder
	fmt.Fprintf(&help, "Usage: %s %s\n", Name, synopsis)
	if fs != nil && len(fs.options) != 0 {
		help.WriteString("\nOptions:\n")
		writeOptions(&help, fs.options)
	}
	WriteLines(output, help.String())
}

func writeOptions(help *strings.Builder, registered []registeredOption) {
	options := slices.Clone(registered)
	slices.SortFunc(options, func(a, b registeredOption) int {
		return strings.Compare(a.Name, b.Name)
	})
	// TerminalCanvas escapes literal tabs, so keep layout in spaces.
	usageLayout := strings.NewReplacer("\n", "\n"+optionUsageIndent, "\t", " ")
	for _, opt := range options {
		help.WriteString(optionIndent)
		help.WriteString(strings.Join(opt.spellings(), ", "))
		if opt.Placeholder != "" {
			fmt.Fprintf(help, " <%s>", opt.Placeholder)
		}
		help.WriteString("\n" + optionUsageIndent)
		help.WriteString(usageLayout.Replace(opt.Usage))
		if opt.defaultText != "" {
			fmt.Fprintf(help, " (default %s)", opt.defaultText)
		}
		help.WriteByte('\n')
	}
}

func (opt Option) spellings() []string {
	names := append([]string{opt.Name}, opt.Aliases...)
	// Short spellings come first even when the long name is canonical.
	slices.SortStableFunc(names, func(a, b string) int {
		if (len(a) == 1) == (len(b) == 1) {
			return 0
		}
		return len(a) - len(b)
	})
	for i, name := range names {
		names[i] = formatOptionName(name)
	}
	return names
}
