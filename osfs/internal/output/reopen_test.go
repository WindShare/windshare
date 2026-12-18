//go:build windows || linux || darwin

package output

import (
	"testing"

	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/core/transfer/receivecontract"
)

func TestReopenMatchingKeepsAmbiguousAndBusyOperations(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	_, first, _ := createPausedNamedSingleFileOp(t, root, 0x11, "first.bin")
	owner, _, second, _ := openActiveNamedSingleFileOp(t, root, 0x21, "second.bin")
	defer owner.Close()
	anyTask := func(transfer.ReceiveIntent, receivecontract.RecoveryScope) bool { return true }
	busyID, err := receivecontract.SelectOperationID(second.OperationID())
	if err != nil {
		t.Fatal(err)
	}
	firstID, err := receivecontract.SelectOperationID(first.OperationID())
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		selector receivecontract.OperationSelection
		match    transfer.RecoveryMatch
		want     LookupKind
	}{
		{receivecontract.AutomaticOperation(), anyTask, LookupAmbiguous},
		{busyID, anyTask, LookupAlreadyRunning},
		{firstID, func(transfer.ReceiveIntent, receivecontract.RecoveryScope) bool { return false }, LookupNotFound},
		{firstID, anyTask, LookupReopened},
	} {
		authority := newBoundAuthority(t, root)
		result, err := authority.ReopenMatching(ctx, tc.selector, tc.match)
		closeErr := authority.Close()
		if err != nil || closeErr != nil || result.Kind() != tc.want {
			t.Fatalf("lookup=%v want=%v err=%v close=%v", result.Kind(), tc.want, err, closeErr)
		}
	}
}
