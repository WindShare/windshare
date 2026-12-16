package command

import (
	"errors"
	"strings"
	"testing"
)

func TestExplicitAliasesShareOneOptionAndParserValue(t *testing.T) {
	flags := NewFlagSet("example")
	var verbose bool
	aliases := []string{"v", "diagnostics"}
	flags.BoolVar(&verbose, false, Option{Name: "verbose", Aliases: aliases, Usage: "show milestones"})
	aliases[0] = "changed"
	// Sharing storage and usage does not make a separately declared switch an alias.
	flags.BoolVar(&verbose, false, Option{Name: "other", Usage: "show milestones"})

	if flags.WasSet("verbose") {
		t.Fatal("registration marked an option as supplied")
	}
	for _, token := range []string{"-v", "--verbose", "--diagnostics", "-verbose"} {
		verbose = false
		if err := ParseNoPositionals(flags, []string{token}); err != nil || !verbose || !flags.WasSet("verbose") || flags.WasSet("other") {
			t.Fatalf("%s: verbose=%t err=%v", token, verbose, err)
		}
	}
	if err := ParseNoPositionals(flags, []string{"--verbose", "-v=false"}); err != nil || verbose {
		t.Fatalf("last spelling must win: verbose=%t err=%v", verbose, err)
	}
	var lines recordedLines
	WriteFlagHelp(&lines, flags, "example")
	help := lines.String()
	if !strings.Contains(help, "-v, --verbose, --diagnostics") || !strings.Contains(help, "--other") ||
		strings.Count(help, "show milestones") != 2 {
		t.Fatalf("help grouped independently registered options or split aliases: %q", help)
	}
}

type customSwitch struct{ observedValue }

func (*customSwitch) IsBoolFlag() bool { return true }

func TestRegistrationMatchesParserArity(t *testing.T) {
	for _, tc := range []struct {
		name     string
		register func(*FlagSet)
	}{
		{"switch with value", func(fs *FlagSet) { fs.BoolVar(new(bool), false, Option{Name: "v", Placeholder: "value"}) }},
		{"missing string value", func(fs *FlagSet) { fs.StringVar(new(string), "", Option{Name: "o"}) }},
		{"missing callback value", func(fs *FlagSet) { fs.Func(Option{Name: "set"}, func(string) error { return nil }) }},
		{"missing custom value", func(fs *FlagSet) { fs.Var(new(observedValue), Option{Name: "mode"}) }},
		{"custom switch with value", func(fs *FlagSet) { fs.Var(new(customSwitch), Option{Name: "quiet", Placeholder: "value"}) }},
		{"bracketed value", func(fs *FlagSet) { fs.StringVar(new(string), "", Option{Name: "o", Placeholder: "<path>"}) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Error("accepted a declaration that disagrees with the parser")
				}
			}()
			tc.register(NewFlagSet("example"))
		})
	}

	fs := NewFlagSet("example")
	sw := new(customSwitch)
	fs.Var(sw, Option{Name: "quiet", Aliases: []string{"q"}})
	rest, err := ParseInterleaved(fs, []string{"-q", "file"})
	if err != nil || sw.text != "true" || len(rest) != 1 || rest[0] != "file" {
		t.Fatalf("custom switch consumed a positional: value=%q rest=%v err=%v", sw.text, rest, err)
	}
}

type observedValue struct {
	text  string
	reads int
}

func (v *observedValue) String() string {
	v.reads++
	return v.text
}

func (v *observedValue) Get() any { return v.String() }

func (v *observedValue) Set(s string) error {
	v.text = s
	return nil
}

func TestHelpUsesRegistrationMetadataAfterParsing(t *testing.T) {
	flags := NewFlagSet("example")
	mode := &observedValue{text: "auto"}
	flags.Var(mode, Option{Name: "mode", Placeholder: "policy"})
	flags.StringVar(new(string), ".", Option{Name: "o", Placeholder: "directory"})
	flags.StringVar(new(string), "", Option{Name: "key", Placeholder: "key-string"})
	flags.BoolVar(new(bool), false, Option{Name: "quiet"})
	flags.BoolVar(new(bool), true, Option{Name: "save"})
	flags.Func(Option{Name: "relay", Placeholder: "url", Usage: "one\ttwo\nthree"}, func(string) error { return nil })

	reads := mode.reads
	var before, after recordedLines
	WriteFlagHelp(&before, flags, "example")
	_, err := ParseInterleaved(flags, []string{"link", "--mode", "custom", "-o", "dest", "--key", "secret", "--help"})
	if !errors.Is(err, ErrHelp) || mode.text != "custom" {
		t.Fatalf("mode=%q err=%v", mode.text, err)
	}
	WriteFlagHelp(&after, flags, "example")
	if mode.reads != reads || after.String() != before.String() {
		t.Fatalf("help read live values or changed after parsing: %q -> %q", before.String(), after.String())
	}
	help := after.String()
	for _, token := range []string{"--mode <policy>", "-o <directory>", "--key <key-string>", "--relay <url>", "auto", `"."`, "true"} {
		if !strings.Contains(help, token) {
			t.Errorf("missing %q in %q", token, help)
		}
	}
	if strings.ContainsAny(help, "\t") || strings.Contains(help, "false") || strings.Contains(help, `""`) {
		t.Errorf("unexpected tab or zero default in %q", help)
	}
}
