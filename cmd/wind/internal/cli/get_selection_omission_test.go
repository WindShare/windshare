package cli

import (
	"fmt"
	"testing"

	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/engine"
)

func TestMissingSelectionReportsDirectoryEvidenceWithTypedPath(t *testing.T) {
	retired := engine.ReceiveRetentionNone
	selection, err := normalizeReceiveSelection([]string{"src/a", "src/linked/photo/", "src/nope"})
	if err != nil {
		t.Fatal(err)
	}
	job := finishedMissingSelectionJob(t)
	job.MissingSelections = []transfer.MissingSelection{
		{Path: "src/linked/photo", PossibleOmission: transfer.DirectoryOmission{DirectoryPath: "src", OmittedChildren: 1}},
		{Path: "src/nope", PossibleOmission: transfer.DirectoryOmission{DirectoryPath: "src", OmittedChildren: 1}},
	}
	code, stderr, _ := reportSettledReceive(t, engine.ReceiveSettlementInput{Result: job}, &retired, selection)
	if code != ExitUsage {
		t.Fatalf("exit=%d stderr=%q", code, stderr)
	}
	assertContainsAndExcludes(t, stderr, []string{
		`--only "src/linked/photo/" (1 item skipped in "src")`,
		`--only "src/nope" (1 item skipped in "src")`,
		"parent folder",
	}, []string{"Correct --only", "2 items skipped"})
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
	assertContainsAndExcludes(t, stderr, []string{"2 more omitted", "paths not shown", "skipped items"}, []string{hidden, "marked", "Correct --only"})
}
