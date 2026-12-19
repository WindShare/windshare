//go:build windows || linux || darwin

package output

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/windshare/windshare/core/content"
	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/core/transfer/receivecontract"
)

func TestRetryPreservesSiblingThroughCheckpointConflict(t *testing.T) {
	for _, mode := range []string{"invalid", "restart revision", "move old revision", "replaced after confirmation", "source restored"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			// Small ranges exercise the same journal and request accounting without a large fixture.
			const small, large, saved = 10 << 10, 100 << 10, 87 << 10
			d := newStagedDownload(t, small)
			intent := d.session.intent
			sibling := &stagedDownload{session: d.session, file: testMaterializationFile(t, d.session, intent, retrySeed+5, "sibling.bin", large, d.file.ParentMaterialization().Admission())}
			original, other := makePatternPayload(small, 0x22), makePatternPayload(large, 0x31)
			for _, x := range []struct {
				stage *stagedDownload
				data  []byte
			}{{d, original[:small/2]}, {sibling, other[:saved]}} {
				tx := x.stage.begin(t, 0)
				if err := tx.WriteRange(ctx, 0, x.data); err != nil {
					t.Fatal(err)
				}
				if _, err := tx.Pause(ctx); err != nil {
					t.Fatal(err)
				}
			}
			d.pauseAndClose(t)
			firstDesc, secondDesc := d.file.Descriptor(), sibling.file.Descriptor()
			first := spySourceFile{id: firstDesc.FileID(), rev: firstDesc.FileRevision(), name: retryLeaf, payload: original}
			second := spySourceFile{id: secondDesc.FileID(), rev: secondDesc.FileRevision(), name: "sibling.bin", payload: other}
			if mode == "invalid" {
				if err := os.WriteFile(d.part, makePatternPayload(small/2, 0x99), privateFileMode); err != nil {
					t.Fatal(err)
				}
			} else {
				first.rev = testID16[content.FileRevision](retrySeed + 9)
				first.payload = makePatternPayload(small+1, 0x19)
			}
			run := func(token string, want transfer.DirectTreeOutcome, smallRanges, largeRanges []content.Range) {
				t.Helper()
				source := newResumeCollisionSpySource(t, intent, []spySourceFile{first, second})
				result := runRetainedJob(t, ctx, Config{RootPath: d.root, RestartCheckpoint: token}, testSelectionSpec(t, retrySeed), intent.OperationID(), source)
				a, b := source.requestedRanges(first.id), source.requestedRanges(second.id)
				if result.Outcome != want || !slices.Equal(a, smallRanges) || !slices.Equal(b, largeRanges) {
					t.Fatalf("outcome %v, requested %v + %v, failures %+v", result.Outcome, a, b, result.Files)
				}
			}
			blocked := func() RecoveryItem {
				t.Helper()
				inv, err := ListOperations(ctx, d.root)
				if err != nil || len(inv.Summaries()) != 1 {
					t.Fatalf("inventory %+v: %v", inv, err)
				}
				summary := inv.Summaries()[0]
				if summary.StagedBytes() != 0 || summary.UnverifiedBytes() != small/2 {
					t.Fatalf("disputed bytes advertised as reusable or lost: %+v", summary)
				}
				if summary.PublishedFiles() != 1 || summary.PublishedBytes() != large {
					t.Fatalf("lost sibling: %+v", summary)
				}
				for _, item := range summary.Items() {
					if item.State() == RecoveryItemBlocked && item.ReviewTarget().Kind == receivecontract.ReviewTemporaryFile &&
						filepath.Join(d.root, filepath.FromSlash(item.ReviewTarget().Path)) == d.part {
						return item
					}
				}
				t.Fatal("missing disputed stage")
				return RecoveryItem{}
			}
			run("", transfer.DirectTreeOutcomePartial, nil, []content.Range{{Offset: saved, End: large}})
			item := blocked()
			token := item.RestartID()
			if mode == "invalid" {
				if token != "" || item.BlockReason() != RecoveryItemBlockCheckpointInvalid {
					t.Fatalf("invalid block: %+v", item)
				}
			} else {
				if token == "" || item.BlockReason() != RecoveryItemBlockRevisionConflict {
					t.Fatalf("revision block: %+v", item)
				}
				run("stale-"+token, transfer.DirectTreeOutcomePartial, nil, nil)
				if blocked().RestartID() != token {
					t.Fatal("stale confirmation changed checkpoint")
				}
			}
			var offset uint64
			switch mode {
			case "source restored":
				first.rev = firstDesc.FileRevision()
				first.payload = original
				offset = small / 2
			case "invalid", "move old revision":
				if err := os.Rename(d.part, filepath.Join(d.root, "disputed")); err != nil {
					t.Fatal(err)
				}
				token = ""
			case "replaced after confirmation":
				if err := os.Rename(d.part, filepath.Join(d.root, "old")); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(d.part, []byte("foreign"), privateFileMode); err != nil {
					t.Fatal(err)
				}
				run(token, transfer.DirectTreeOutcomePartial, nil, nil)
				requireScratchContents(t, d.part, "foreign")
				if b := blocked(); b.RestartID() != "" || b.BlockReason() == RecoveryItemBlockRevisionConflict {
					t.Fatalf("conflict still offered unsafe restart: %+v", b)
				}
				return
			}
			run(token, transfer.DirectTreeOutcomeSuccess, []content.Range{{Offset: offset, End: uint64(len(first.payload))}}, nil)
			for name, payload := range map[string][]byte{d.final: first.payload, filepath.Join(filepath.Dir(d.final), second.name): other} {
				if got, err := os.ReadFile(name); err != nil || !bytes.Equal(got, payload) {
					t.Fatalf("wrong delivered content: %v", err)
				}
			}
		})
	}
}
