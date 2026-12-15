package command

import (
	"flag"
	"strings"
	"testing"
	"time"
)

func TestFlagDefaultsSpellOptionsTheWayTheyAreTyped(t *testing.T) {
	flags := NewFlagSet("example")
	flags.String("o", ".", "output `directory`")
	flags.String("key", "", "separate `key` string")
	flags.Bool("redownload", false, "start again")
	flags.Func("relay", "use this relay `url`", func(string) error { return nil })
	flags.Duration("wait-timeout", 10*time.Second, "maximum `duration` to wait")

	want := "" +
		"  --key <key>\n" +
		"        separate key string\n" +
		"  -o <directory>\n" +
		"        output directory (default \".\")\n" +
		"  --redownload\n" +
		"        start again\n" +
		"  --relay <url>\n" +
		"        use this relay url\n" +
		"  --wait-timeout <duration>\n" +
		"        maximum duration to wait (default 10s)\n"
	if got := FlagDefaults(flags); got != want {
		t.Fatalf("FlagDefaults =\n%s\nwant\n%s", got, want)
	}
}

type sharedSelectionFlag struct{ target *string }

func (f sharedSelectionFlag) String() string     { return "" }
func (f sharedSelectionFlag) Set(v string) error { *f.target = v; return nil }

func TestFlagDefaultsMergeOnlySpellingsOfOneDestination(t *testing.T) {
	flags := NewFlagSet("example")
	var verbose, quiet, json bool
	var selection string
	flags.BoolVar(&verbose, "v", false, "show diagnostic milestones")
	flags.BoolVar(&verbose, "verbose", false, "show diagnostic milestones")
	flags.BoolVar(&quiet, "q", false, "show diagnostic milestones")
	flags.BoolVar(&json, "json", false, "write JSON")
	// Distinct value structs can share a target yet mean different things,
	// like --trace and --trace-dir; they must stay separate entries.
	flags.Var(sharedSelectionFlag{target: &selection}, "trace", "exact `file`")
	flags.Var(sharedSelectionFlag{target: &selection}, "trace-dir", "generated file in this `directory`")

	got := FlagDefaults(flags)
	for _, entry := range []string{"  -v, --verbose\n", "  -q\n", "  --json\n", "  --trace <file>\n", "  --trace-dir <directory>\n"} {
		if strings.Count(got, entry) != 1 {
			t.Fatalf("want exactly one %q entry in:\n%s", entry, got)
		}
	}
	if strings.Contains(got, "  --verbose\n") || strings.Count(got, "show diagnostic milestones") != 2 {
		t.Fatalf("alias spellings were not rendered as one option:\n%s", got)
	}
}

func TestFlagDefaultsKeepDifferentlyDescribedSpellingsApart(t *testing.T) {
	flags := NewFlagSet("example")
	var quiet, dryRun bool
	var mode string
	flags.BoolVar(&quiet, "q", false, "print less")
	flags.BoolVar(&quiet, "quiet", false, "print less output")
	flags.StringVar(&mode, "m", "auto", "transfer `mode`")
	flags.StringVar(&mode, "mode", "fast", "transfer `mode`")
	// Registration order puts the long spelling first; help still leads with -n.
	flags.BoolVar(&dryRun, "dry-run", false, "plan only")
	flags.BoolVar(&dryRun, "n", false, "plan only")

	got := FlagDefaults(flags)
	for _, entry := range []string{
		"  -q\n        print less\n",
		"  --quiet\n        print less output\n",
		"  -m <mode>\n        transfer mode (default \"auto\")\n",
		"  --mode <mode>\n        transfer mode (default \"fast\")\n",
		"  -n, --dry-run\n        plan only\n",
	} {
		if strings.Count(got, entry) != 1 {
			t.Fatalf("want exactly one %q entry in:\n%s", entry, got)
		}
	}
}

func TestFlagDefaultsShowOnlyMeaningfulDefaults(t *testing.T) {
	flags := flag.NewFlagSet("example", flag.ContinueOnError)
	flags.String("empty", "", "no default")
	flags.String("mode", "auto", "policy")
	flags.Bool("on", true, "enabled")
	flags.Bool("off", false, "disabled")
	flags.Int("zero", 0, "count")
	flags.Uint64("limit", 3, "count")

	got := FlagDefaults(flags)
	for _, want := range []string{"policy (default \"auto\")\n", "enabled (default true)\n", "count (default 3)\n"} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in:\n%s", want, got)
		}
	}
	for _, unwanted := range []string{"no default (default", "disabled (default", "count (default 0)"} {
		if strings.Contains(got, unwanted) {
			t.Fatalf("zero default %q rendered in:\n%s", unwanted, got)
		}
	}
}
