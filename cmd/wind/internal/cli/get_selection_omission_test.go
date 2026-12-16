package cli

import (
	"testing"

	"fmt"

	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/engine"
)

func TestMissingSelectionMarksPathsBesideSkippedItems(t *testing.T) {
	selection := missingSelectionFixture()
	retired := engine.ReceiveRetentionNone
	marked := finishedMissingSelectionJob(t)
	marked.MissingSelectionOmissions = map[string]transfer.SelectionOmission{"src/nope": {Directory: "src", Count: 1}}
	plural := finishedMissingSelectionJob(t)
	plural.MissingSelectionOmissions = map[string]transfer.SelectionOmission{"src/nope": {Directory: "src", Count: 3}}
	for _, tc := range []struct {
		name    string
		input   engine.ReceiveSettlementInput
		present []string
		absent  []string
	}{
		{
			name:  "path beside skipped items keeps the typo guidance as the alternative",
			input: engine.ReceiveSettlementInput{Result: marked},
			present: []string{
				"Not found in this share:",
				`--only "src/nope" (the sender skipped 1 item in "src")`,
				"--only paths start with the shared file or folder name (<name>/...) and are case-sensitive.",
				"A marked path may be one of the skipped items. If it is correct, ask the sender to check the skipped names and reasons, fix the source, and share it again.",
				"Correct any unmarked path, or a marked one if it was mistyped, and run wind get with the intended selection.",
			},
			absent: []string{"Correct --only and run wind get"},
		},
		{
			name:  "several skipped items use the plural",
			input: engine.ReceiveSettlementInput{Result: plural},
			present: []string{
				`(the sender skipped 3 items in "src")`,
			},
		},
		{
			name:  "path in a completely listed folder keeps the existing guidance",
			input: engine.ReceiveSettlementInput{Result: finishedMissingSelectionJob(t)},
			present: []string{
				"Not found in this share:",
				"  --only \"src/nope\"\n",
				"Correct --only and run wind get with the intended selection.",
			},
			absent: []string{"skipped", "marked", "Otherwise", "unmarked"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, stderr, _ := reportSettledReceive(t, tc.input, &retired, selection)
			if code != ExitUsage {
				t.Fatalf("exit=%d want=%d stderr=%q", code, ExitUsage, stderr)
			}
			assertContainsAndExcludes(t, stderr, tc.present, tc.absent)
		})
	}
}

func TestMissingSelectionFoldStillReportsHiddenMarkedPaths(t *testing.T) {
	retired := engine.ReceiveRetentionNone
	paths := make([]string, 0, maxReportedMissingSelections+2)
	for index := range maxReportedMissingSelections + 2 {
		paths = append(paths, fmt.Sprintf("src/m%02d", index))
	}
	selection := receiveSelection{paths: paths, typed: paths}
	job := finishedMissingSelectionJob(t)
	job.MissingSelectionPaths = paths
	hidden := paths[len(paths)-1]
	job.MissingSelectionOmissions = map[string]transfer.SelectionOmission{
		hidden: {Directory: "src", Count: 2},
	}
	code, stderr, _ := reportSettledReceive(t, engine.ReceiveSettlementInput{Result: job}, &retired, selection)
	if code != ExitUsage {
		t.Fatalf("exit=%d want=%d stderr=%q", code, ExitUsage, stderr)
	}
	assertContainsAndExcludes(t, stderr, []string{
		"  2 more omitted.",
		"Some unlisted paths may be items the sender skipped.",
		"A marked path may be one of the skipped items.",
		"Correct any unmarked path, or a marked one if it was mistyped, and run wind get with the intended selection.",
	}, []string{"(the sender skipped", fmt.Sprintf("%q", hidden)})

	job.MissingSelectionOmissions = nil
	_, stderr, _ = reportSettledReceive(t, engine.ReceiveSettlementInput{Result: job}, &retired, selection)
	assertContainsAndExcludes(t, stderr, []string{
		"  2 more omitted.", "Correct --only and run wind get with the intended selection.",
	}, []string{"unlisted", "skipped", "marked"})
}
