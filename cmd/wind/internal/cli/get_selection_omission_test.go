package cli

import (
	"fmt"
	"strings"
	"testing"

	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/engine"
)

func TestMissingSelectionReportsDirectoryEvidenceWithTypedPath(t *testing.T) {
	retired := engine.ReceiveRetentionNone
	selection, err := normalizeReceiveSelection([]string{"src/a", "src/linked/photo/", "docs/typo", "src/nope", "other/missing"})
	if err != nil {
		t.Fatal(err)
	}
	job := finishedMissingSelectionJob(t)
	src := transfer.DirectoryOmission{DirectoryPath: "src", OmittedChildren: 1}
	job.MissingSelections = []transfer.MissingSelection{
		{Path: "docs/typo"},
		{Path: "other/missing", PossibleOmission: transfer.DirectoryOmission{DirectoryPath: "other", OmittedChildren: 2}},
		{Path: "src/linked/photo", PossibleOmission: src},
		{Path: "src/nope", PossibleOmission: src},
	}
	code, stderr, _ := reportSettledReceive(t, engine.ReceiveSettlementInput{Result: job}, &retired, selection)
	if code != ExitUsage {
		t.Fatalf("exit=%d stderr=%q", code, stderr)
	}
	assertContainsAndExcludes(t, stderr, []string{
		`--only "src/linked/photo/" (possibly skipped)`,
		`--only "src/nope" (possibly skipped)`,
		`--only "docs/typo"`,
		`2 items in "other"`,
		"wind get", "ask the sender",
	}, []string{`--only "docs/typo" (possibly skipped)`, `--only "src/a"`})
	if strings.Count(stderr, `1 item in "src"`) != 1 {
		t.Fatalf("expected one directory count for both missing paths: %q", stderr)
	}
}

func TestMissingSelectionFoldKeepsHiddenEvidence(t *testing.T) {
	retired := engine.ReceiveRetentionNone
	job := finishedMissingSelectionJob(t)
	job.MissingSelections = nil
	var paths []string
	for index := range maxReportedMissingSelections + 1 {
		path := fmt.Sprintf("complete/m%02d", index)
		paths = append(paths, path)
		job.MissingSelections = append(job.MissingSelections, transfer.MissingSelection{Path: path})
	}
	const hidden = "src/missing"
	paths = append(paths, hidden)
	selection := receiveSelection{paths: paths, typed: paths}
	job.MissingSelections = append(job.MissingSelections, transfer.MissingSelection{
		Path: hidden, PossibleOmission: transfer.DirectoryOmission{DirectoryPath: "src", OmittedChildren: 2},
	})
	code, stderr, _ := reportSettledReceive(t, engine.ReceiveSettlementInput{Result: job}, &retired, selection)
	if code != ExitUsage {
		t.Fatalf("exit=%d stderr=%q", code, stderr)
	}
	assertContainsAndExcludes(t, stderr, []string{"2 more omitted", "paths not shown", "skipped items", "wind get", "ask the sender"}, []string{hidden, `in "src"`})
}
