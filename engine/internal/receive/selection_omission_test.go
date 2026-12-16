package receive

import (
	"maps"
	"testing"

	"github.com/windshare/windshare/core/transfer"
)

func TestSettleCarriesMissingSelectionOmissionsOnlyWhenAbsenceIsProved(t *testing.T) {
	omissions := map[string]transfer.SelectionOmission{"tree/link.txt": {Directory: "tree", Count: 1}}
	proved := transfer.JobResult{
		Outcome:                    transfer.DirectTreeOutcomePartial,
		SelectionFailureReason:     transfer.SelectionFailureTargetMissing,
		SelectionResolutionFailure: transfer.ErrSelectionTargetMissing,
		MissingSelectionPaths:      []string{"tree/link.txt"},
		MissingSelectionOmissions:  omissions,
		Progress:                   transfer.ReceiveProgressSnapshot{Discovery: transfer.DiscoveryComplete, CountersExact: true},
	}
	settled, err := Settle(SettlementInput{Result: proved})
	if err != nil || !maps.Equal(settled.Value.MissingSelectionOmissions, omissions) {
		t.Fatalf("settled=%+v err=%v", settled.Value.MissingSelectionOmissions, err)
	}
	settled.Value.MissingSelectionOmissions["tree/link.txt"] = transfer.SelectionOmission{Directory: "mutated"}
	if omissions["tree/link.txt"].Directory != "tree" {
		t.Fatal("settlement shared the transfer result's omission map")
	}

	unproved := proved
	unproved.Outcome = transfer.DirectTreeOutcomePaused
	settled, err = Settle(SettlementInput{Result: unproved})
	if err != nil || settled.Value.MissingSelectionOmissions != nil {
		t.Fatalf("unproved absence leaked omissions: %+v err=%v", settled.Value.MissingSelectionOmissions, err)
	}
}
