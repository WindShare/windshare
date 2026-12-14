package output

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/content"
	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/core/transfer/fault"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"golang.org/x/sys/windows"
)

func TestBusyResultDirectoryPreservesResume(t *testing.T) {
	const seed, size, prefix = 0x41, 32 << 10, 16 << 10
	const name = "partial.bin"
	ctx := t.Context()
	payload := makePatternPayload(size, seed)
	root, sel, intent, part, final := setupPausedPartialFile(t, seed, name, size, []struct {
		offset uint64
		data   []byte
	}{{0, payload[:prefix]}}, true)
	byID, err := receivecontract.SelectOperationID(intent.OperationID())
	if err != nil {
		t.Fatal(err)
	}
	journal := filepath.Join(filepath.Dir(part), journalFileName)
	before, err := os.ReadFile(journal)
	if err != nil {
		t.Fatal(err)
	}
	func() {
		h := openDirExclusive(t, filepath.Dir(final))
		defer windows.CloseHandle(h)
		for _, selector := range []receivecontract.OperationSelection{receivecontract.AutomaticOperation(), byID} {
			a := newBoundAuthority(t, root)
			lookup, err := a.SelectOperation(ctx, sel, selector)
			defer a.Close()
			diag, ok := DiagnosticFor(err)
			code, _ := diag.Fault.OutputCode()
			if !ok || diag.Stage != FailureOpen || diag.NativeErrorClass != NativeErrorSharingViolation ||
				code != fault.OutputFileAlreadyActive || diag.Fault.Scope() != fault.ScopeOutputPause ||
				!errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
				t.Fatalf("locked lookup %v = (%v, %v), diagnostic %+v", selector.Kind(), lookup.Kind(), err, diag)
			}
		}
	}()
	if after, err := os.ReadFile(journal); err != nil || !bytes.Equal(before, after) {
		t.Fatalf("busy attempt changed state.log: %v", err)
	}
	inv, err := ListOperations(ctx, root)
	if rows := inv.Summaries(); err != nil || len(rows) != 1 || rows[0].State() != RecoveryOperationResumable ||
		rows[0].Busy() || rows[0].StagedBytes() != prefix || rows[0].OperationID() != intent.OperationID() {
		t.Fatalf("after unlock: %+v, %v", rows, err)
	}
	a := newBoundAuthority(t, root)
	lookup, err := a.SelectOperation(ctx, sel, byID)
	if closeErr := a.Close(); closeErr != nil || err != nil || lookup.Kind() != LookupReopened {
		t.Fatalf("reopen by ID = (%v, %v), close: %v", lookup.Kind(), err, closeErr)
	}

	target := testID16[catalog.FileID](seed + 2)
	source := newResumeCollisionSpySource(t, intent, []spySourceFile{
		{id: target, rev: testID16[content.FileRevision](seed + 3), name: name, payload: payload},
	})
	result := runReopenedTransferJob(t, ctx, root, sel, intent.OperationID(), source)
	if got := source.requestedRanges(target); result.Outcome != transfer.DirectTreeOutcomeSuccess ||
		!slices.Equal(got, []content.Range{{Offset: prefix, End: size}}) {
		t.Fatalf("retry outcome=%v requested=%v", result.Outcome, got)
	}
	if data, err := os.ReadFile(final); err != nil || !bytes.Equal(data, payload) {
		t.Fatalf("published data mismatch: length=%d err=%v", len(data), err)
	}
}
