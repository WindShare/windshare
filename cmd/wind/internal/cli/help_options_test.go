package cli

import (
	"bytes"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/windshare/windshare/cmd/wind/internal/command"
)

// Option entries must use the spellings that the parser diagnostics name and
// that the top-level synopses advertise: "-o" for one letter, "--key" for
// words, a <placeholder> for values, and aliases of one switch on one entry.
var helpOptionEntry = regexp.MustCompile(`^  (-[A-Za-z]|--[a-z][a-z0-9-]+)(, --[a-z][a-z0-9-]+)*( <([a-z][A-Za-z-]*)>)?$`)

// flag.UnquoteUsage falls back to these Go type names when a registration has
// no backquoted placeholder. "duration" stays allowed because wait-timeout
// names it deliberately and it describes the accepted value.
var typeNamePlaceholders = []string{"string", "value", "int", "uint", "float", "bool"}

func TestCommandHelpSpellsOptionsAsTyped(t *testing.T) {
	probe := &App{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}, Stdin: strings.NewReader("")}
	defer probe.closeTerminalOutput()
	var topics [][]string
	var walk func(node command.Node, prefix []string)
	walk = func(node command.Node, prefix []string) {
		for _, child := range node.Subcommands() {
			path := append(slices.Clone(prefix), child.Name())
			topics = append(topics, path)
			if child.IsGroup() {
				walk(child, path)
			}
		}
	}
	walk(probe.rootCommand(), nil)

	optionTopics := 0
	for _, topic := range topics {
		_, help, _ := runHelpTopicCase(t, append(slices.Clone(topic), "--help"))
		_, options, found := strings.Cut(help, "\nOptions:\n")
		if !found {
			continue
		}
		optionTopics++
		for line := range strings.SplitSeq(options, "\n") {
			if line == "" || strings.HasPrefix(line, "        ") {
				continue
			}
			match := helpOptionEntry.FindStringSubmatch(line)
			if match == nil {
				t.Errorf("wind %s --help option entry %q is not spelled as typed", strings.Join(topic, " "), line)
				continue
			}
			if slices.Contains(typeNamePlaceholders, match[4]) {
				t.Errorf("wind %s --help option entry %q uses a Go type name; add a backquoted placeholder to its usage", strings.Join(topic, " "), line)
			}
		}
		if strings.Contains(options, "  -v\n") || strings.Contains(options, "  --verbose\n") {
			t.Errorf("wind %s --help lists -v and --verbose as separate options:\n%s", strings.Join(topic, " "), options)
		}
	}
	if optionTopics < 4 {
		t.Fatalf("expected get, share, resume retry, and relay add to render options; got %d topics", optionTopics)
	}
}
