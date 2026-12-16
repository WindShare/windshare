package cli

import (
	"testing"

	"github.com/windshare/windshare/engine"
)

func TestMissingSelectionMarksPathsBesideSkippedItems(t *testing.T) {
	selection := missingSelectionFixture()
	retired := engine.ReceiveRetentionNone
	marked := finishedMissingSelectionJob(t)
	marked.MissingSelectionOmissions = map[string]string{"src/nope": "src"}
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
				`--only "src/nope" (the sender skipped items in "src")`,
				"--only paths start with the shared file or folder name (<name>/...) and are case-sensitive.",
				"A marked path may be one of the skipped items. If it is correct, ask the sender to check the skipped names and reasons, fix the source, and share it again.",
				"Otherwise, correct --only and run wind get with the intended selection.",
			},
			absent: []string{"Correct --only and run wind get"},
		},
		{
			name:  "path in a completely listed folder keeps the existing guidance",
			input: engine.ReceiveSettlementInput{Result: finishedMissingSelectionJob(t)},
			present: []string{
				"Not found in this share:",
				"  --only \"src/nope\"\n",
				"Correct --only and run wind get with the intended selection.",
			},
			absent: []string{"skipped", "marked", "Otherwise"},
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
