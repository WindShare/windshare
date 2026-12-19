package receive

import (
	"slices"
	"testing"

	"github.com/windshare/windshare/core/transfer"
)

func TestSettleCarriesOmissionEvidenceOnlyWhenAbsenceIsProved(t *testing.T) {
	missing := []transfer.MissingSelection{{
		Path:             "tree/link.txt",
		PossibleOmission: transfer.DirectoryOmission{DirectoryPath: "tree", OmittedChildren: 1},
	}}
	proved := transfer.JobResult{
		Outcome:                    transfer.DirectTreeOutcomePartial,
		SelectionFailureReason:     transfer.SelectionFailureTargetMissing,
		SelectionResolutionFailure: transfer.ErrSelectionTargetMissing,
		MissingSelections:          missing,
		Progress:                   transfer.ReceiveProgressSnapshot{Discovery: transfer.DiscoveryComplete, CountersExact: true},
	}
	settled, err := Settle(SettlementInput{Result: proved})
	if err != nil || !slices.Equal(settled.Value.MissingSelections, missing) {
		t.Fatalf("settled=%+v err=%v", settled.Value.MissingSelections, err)
	}
	settled.Value.MissingSelections[0].PossibleOmission.DirectoryPath = "mutated"
	if missing[0].PossibleOmission.DirectoryPath != "tree" {
		t.Fatal("settlement shared the transfer result's evidence")
	}

	unproved := proved
	unproved.Outcome = transfer.DirectTreeOutcomePaused
	settled, err = Settle(SettlementInput{Result: unproved})
	if err != nil || settled.Value.MissingSelections != nil {
		t.Fatalf("unproved absence leaked omissions: %+v err=%v", settled.Value.MissingSelections, err)
	}
}
