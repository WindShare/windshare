//go:build windows || linux || darwin

package output

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/core/transfer/receivecontract"
)

func TestPublicationReviewUsesReservedAndRepairedNames(t *testing.T) {
	for _, single := range []bool{true, false} {
		requested := receivecontract.DefaultResultRootName
		if single {
			requested = retirementFileName
		}
		t.Run(requested, func(t *testing.T) {
			root := t.TempDir()
			if err := os.WriteFile(filepath.Join(root, requested), []byte("unrelated"), privateFileMode); err != nil {
				t.Fatal(err)
			}
			var auth *Authority
			var op *Operation
			if single {
				auth, op, _ = openActiveSingleFileOp(t, root, retrySeed)
			} else {
				var session *Session
				auth, session, _, _ = openTestResultRootSession(t, root, retrySeed)
				op = session.op
			}
			defer auth.Close()
			res, _ := op.intent.MaterializationPlan().DestinationReservation()
			logical, physical := res.RequestedName(), res.PhysicalName()
			if logical == physical {
				t.Fatal("expected a collision-safe destination")
			}
			if !single {
				for _, mapping := range []NameMapping{
					{LogicalPath: logical + "/CON", PhysicalComponent: "repaired-dir", Directory: true},
					{LogicalPath: logical + "/CON/AUX", PhysicalComponent: "repaired-file"},
				} {
					if err := op.journal.recordName(mapping); err != nil {
						t.Fatal(err)
					}
					logical = mapping.LogicalPath
					physical += "/" + mapping.PhysicalComponent
				}
			}
			final := filepath.Join(root, filepath.FromSlash(physical))
			if err := os.MkdirAll(filepath.Dir(final), privateDirMode); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(final, []byte("unverified"), privateFileMode); err != nil {
				t.Fatal(err)
			}
			id := testID16[catalog.FileID](retrySeed + 2)
			guard := stageGuard{FileID: id, Path: logical, PartName: partFileName(id, transfer.MaterializationLocatorDigest{1}), Reason: transfer.ItemBlockPublicationAmbiguous}
			stage := filepath.Join(op.opDir.Path(), guard.PartName)
			if err := op.journal.recordGuard(guard); err != nil {
				t.Fatal(err)
			}
			if err := auth.Close(); err != nil {
				t.Fatal(err)
			}
			check := func(kind receivecontract.ReviewKind, path string) {
				t.Helper()
				s, err := (Recovery{RootPath: root}).Lookup(t.Context(), res.OperationID())
				if err != nil || len(s.Items()) != 1 {
					t.Fatalf("lookup: %+v, %v", s, err)
				}
				item := s.Items()[0]
				if item.CanonicalPath() != logical || item.RestartID() != "" ||
					item.ReviewTarget() != (receivecontract.ReviewTarget{Kind: kind, Path: path}) {
					t.Fatalf("review %s %q: %+v", kind, path, item)
				}
			}
			check(receivecontract.ReviewDestinationFile, physical)
			if err := os.Rename(final, filepath.Join(root, "moved")); err != nil {
				t.Fatal(err)
			}
			check(receivecontract.ReviewDirectory, filepath.ToSlash(filepath.Dir(physical)))
			if err := os.WriteFile(stage, []byte("reoccupied"), privateFileMode); err != nil {
				t.Fatal(err)
			}
			check(receivecontract.ReviewTemporaryFile, ControlDirName+"/"+op.opDirName+"/"+guard.PartName)
			requireScratchContents(t, filepath.Join(root, requested), "unrelated")
		})
	}
}
