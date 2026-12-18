package desktop

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/windshare/windshare/adapters/filesystem"
	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/recovery"
	"github.com/windshare/windshare/host/desktop/internal/filereview"
)

func TestFileConflictRetryTargetsOriginalOperationAcrossRestart(t *testing.T) {
	for _, origin := range []string{"settled", "restored"} {
		t.Run(origin, func(t *testing.T) {
			const saved = 87 << 30
			op := receivecontract.OperationID{1}
			share := catalog.ShareInstance{7}
			root := t.TempDir()
			rules, err := transfer.NewPathSelectionRules([]string{"folder"})
			if err != nil {
				t.Fatal(err)
			}
			block := recovery.BlockedItem{PathKnown: true, ArtifactPath: "folder/file.bin", Reason: recovery.BlockedRevisionConflict,
				ReviewTarget: receivecontract.ReviewTarget{Kind: receivecontract.ReviewTemporaryFile, Path: ".windshare-tmp/" + encodeIdentity(op[:]) + "/disputed.part"}, RestartID: strings.Repeat("ab", 32)}
			inventory := recovery.Snapshot{Operations: []recovery.Operation{{
				ID: op, State: recovery.OperationResumable, BlockedItems: []recovery.BlockedItem{block},
				Retained: &recovery.RetainedMetadata{StagedBytes: saved, EntryKind: recovery.OperationKindDirectory, Selection: &rules, ShareInstance: share},
			}}}
			var starts []engine.ReceiveRequest
			app := newApplication("file-restart", dependencies{
				log: func(string, any) {}, close: func(context.Context) error { return nil },
				startReceive: func(_ context.Context, req engine.ReceiveRequest, _ receiveSessionHandle) (receiveTaskHandle, error) {
					starts = append(starts, req)
					return nil, errors.New("stop before network")
				},
				lookupRetainedReceive: func(_ context.Context, dir string, id receivecontract.OperationID) (*recovery.Operation, error) {
					if dir != root || id != op {
						t.Errorf("unexpected recovery target: %q/%x", dir, id)
					}
					return &inventory.Operations[0], nil
				},
				discardReceive: func(context.Context, string, receivecontract.OperationID, receivecontract.DiscardPolicy) (recovery.DiscardReport, error) {
					t.Error("file restart entered task discard")
					return recovery.DiscardReport{}, errors.New("unexpected discard")
				},
			})
			t.Cleanup(func() { _ = app.close() })
			app.mu.Lock()
			app.discoveryRoot = root
			if origin == "settled" {
				tr := &receiveTransferRecord{id: "live", state: ReceiveTransferPartial, destinationRoot: root, receiveOpID: op,
					retention: engine.ReceiveRetentionCheckpoints, canRetry: true, selectionRules: rules, selection: &rules, shareInstance: share}
				tr.itemFailures = projectReceiveItemFailures(engine.ReceiveItemFailures{
					Files: []engine.ReceiveFileFailure{
						{Path: block.ArtifactPath, Kind: engine.ReceiveFileFailureItemBlocked, ItemBlock: transfer.ItemBlockRevisionConflict},
						{Path: "folder/unavailable", Kind: engine.ReceiveFileFailureSourceUnavailable},
					},
				})
				app.receives[tr.id] = tr
			} else {
				app.receiveStage = &receiveSessionRecord{id: "session", state: ReceiveSessionConnected, hasCapability: true, shareInstance: share, handle: newFakeReceiveSession(nil), stageActive: true}
			}
			app.applyRetainedSnapshotLocked(root, inventory)
			app.applyRetainedSnapshotLocked(root, inventory)
			app.mu.Unlock()
			row := app.snapshot().Receives[0]
			want := ReceiveItemFailureView{Path: block.ArtifactPath, Kind: block.Reason.String(), ReviewTarget: block.ReviewTarget, RestartID: block.RestartID}
			if !row.CanResume || row.RestartReusableBytes != saved || len(row.ItemFailures) == 0 || row.ItemFailures[0] != want {
				t.Fatalf("missing file recovery: %+v", row)
			}
			if origin == "settled" && (len(row.ItemFailures) != 2 || row.ItemFailures[1].Kind != "source_unavailable") {
				t.Fatalf("lost independent failure: %+v", row)
			}
			// Only the final file can be restarted, without visiting the middle page.
			var blocks recovery.BlockedItems
			for i := range 2 * maxReceiveItemFailureViews {
				blocks = append(blocks, recovery.BlockedItem{
					PathKnown: true, ArtifactPath: fmt.Sprintf("folder/%02d.bin", i),
					Reason:       recovery.BlockedOwnedObjectUnknown,
					ReviewTarget: receivecontract.ReviewTarget{Kind: receivecontract.ReviewDirectory, Path: "."},
				})
			}
			inventory.Operations[0].BlockedItems = append(blocks, block)
			if !inventory.Valid() {
				t.Fatal("invalid conflict inventory")
			}
			refresh := func() ReceiveView {
				app.mu.Lock()
				app.applyRetainedSnapshotLocked(root, inventory)
				app.mu.Unlock()
				return app.snapshot().Receives[0]
			}
			row = refresh()
			pages := row.ConflictPages
			if pages.Total != len(blocks)+1 || len(row.ItemFailures) != maxReceiveItemFailureViews ||
				slices.Contains(row.ItemFailures, want) || refresh().ConflictPages != pages {
				t.Fatalf("unstable or unbounded summary: %+v", row)
			}
			// A new default cannot invalidate the pending file action in the original folder.
			nextRoot := t.TempDir()
			app.mu.Lock()
			app.applyRetainedSnapshotLocked(nextRoot, recovery.Snapshot{})
			app.mu.Unlock()
			page := Request{ID: "page", Command: "receive_conflict_page", OperationID: row.OperationID,
				ConflictPage: &filereview.PageRequest{Revision: pages.Revision, Offset: len(blocks)}}
			if msg := app.execute(page); msg.Snapshot != nil || msg.Error != nil || !slices.Equal(msg.ConflictPage, []ReceiveItemFailureView{want}) {
				t.Fatalf("last page: %+v", msg)
			}
			req := Request{ID: "stale", Command: "receive_resume", OperationID: row.OperationID, RestartCheckpoint: "other"}
			if msg := app.execute(req); msg.Error == nil || msg.Error.Code != "receive_discard_target_changed" {
				t.Fatalf("accepted stale restart: %+v", msg)
			}
			req.ID = "confirmed"
			req.RestartCheckpoint = block.RestartID
			for range 2 {
				if msg := app.execute(req); msg.Error != nil {
					t.Fatal(msg.Error)
				}
				app.work.Wait()
			}
			if len(starts) != 1 || starts[0].Admission != engine.ReceiveResumeExisting || starts[0].OperationID != op || starts[0].Selection == nil {
				t.Fatalf("unexpected restart: %+v", starts)
			}
			factory, ok := starts[0].Output.(filesystem.FilesystemOutput)
			if !ok || factory.RootPath != root || factory.RestartCheckpoint != block.RestartID {
				t.Fatalf("wrong output: %+v", factory)
			}
			if after := app.snapshot().Receives[0]; after.ConflictPages != pages {
				t.Fatalf("rejected admission lost the inventory: %+v", after)
			}
			inventory.Operations[0].BlockedItems[len(blocks)].RestartID = strings.Repeat("cd", 32)
			if refresh().ConflictPages == pages {
				t.Fatal("change outside first page kept old revision")
			}
			if msg := app.execute(page); msg.Error == nil || msg.Error.Code != "receive_conflicts_changed" {
				t.Fatalf("accepted stale page after refresh: %+v", msg)
			}
			expired := req
			expired.ID = "expired"
			if msg := app.execute(expired); msg.Error == nil || msg.Error.Code != "receive_discard_target_changed" {
				t.Fatalf("accepted expired file action: %+v", msg)
			}
			req.RestartCheckpoint = "changed"
			if msg := app.execute(req); msg.Error == nil || msg.Error.Code != "request_id_conflict" {
				t.Fatalf("changed replay: %+v", msg)
			}
		})
	}
}

func TestLiveFileBlocksUseInventoryReasons(t *testing.T) {
	var files []engine.ReceiveFileFailure
	var blocks []recovery.BlockedItem
	for _, pair := range []struct {
		live transfer.ItemBlockReason
		disk recovery.BlockedReason
	}{
		{transfer.ItemBlockCheckpointInvalid, recovery.BlockedCheckpointInvalid},
		{transfer.ItemBlockRevisionConflict, recovery.BlockedRevisionConflict},
		{transfer.ItemBlockOwnedObjectUnknown, recovery.BlockedOwnedObjectUnknown},
		{transfer.ItemBlockPublicationAmbiguous, recovery.BlockedPublicationUnknown},
	} {
		files = append(files, engine.ReceiveFileFailure{Path: "file", Kind: engine.ReceiveFileFailureItemBlocked, ItemBlock: pair.live})
		blocks = append(blocks, recovery.BlockedItem{PathKnown: true, ArtifactPath: "file", Reason: pair.disk})
	}
	var view ReceiveView
	view.projectFailures(filereview.Inventory{}, projectReceiveItemFailures(engine.ReceiveItemFailures{Files: files}))
	live := view.ItemFailures
	disk, _ := filereview.New("", receivecontract.OperationID{1}, blocks).Summary()
	if !slices.Equal(live, disk) {
		t.Fatalf("live %v vs disk %v", live, disk)
	}
}

func TestInventoryMergesDestinationConflictsByLogicalPath(t *testing.T) {
	const key = "folder/a.bin"
	target := receivecontract.ReviewTarget{Kind: receivecontract.ReviewDestinationFile, Path: "folder (1)/repaired.bin"}
	tr := receiveTransferRecord{retention: engine.ReceiveRetentionCheckpoints}
	tr.itemFailures = projectReceiveItemFailures(engine.ReceiveItemFailures{Files: []engine.ReceiveFileFailure{
		{Path: key, Kind: engine.ReceiveFileFailureCollision},
		{Path: "folder/sub/a.bin", Kind: engine.ReceiveFileFailureCollision},
		{Path: "unrelated", Kind: engine.ReceiveFileFailureSourceUnavailable},
	}})
	blocks := recovery.BlockedItems{
		{PathKnown: true, ArtifactPath: key, Reason: recovery.BlockedPublicationUnknown, ReviewTarget: target},
	}
	ret := &retainedReceiveRecord{receiveProgress: receiveProgress{checkpoint: checkpointPresent}, conflicts: filereview.New("", receivecontract.OperationID{1}, blocks)}
	for range 2 {
		tr.applyInventoryProgress(ret)
		v := projectReceiveView(&tr)
		if len(v.ItemFailures) != 3 || v.OmittedItemFailures != 0 ||
			v.ItemFailures[0].Kind != recovery.BlockedPublicationUnknown.String() || v.ItemFailures[0].ReviewTarget != target ||
			v.ItemFailures[1].Path != "folder/sub/a.bin" || v.ItemFailures[2].Path != "unrelated" {
			t.Fatalf("merged conflicts: %+v", v)
		}
	}
	// An inventory item omitted from the summary is still the same file.
	for range maxReceiveItemFailureViews {
		blocks = append(recovery.BlockedItems{{Reason: recovery.BlockedCheckpointInvalid}}, blocks...)
	}
	ret.conflicts = filereview.New("", receivecontract.OperationID{1}, blocks)
	tr.itemFailures = projectReceiveItemFailures(engine.ReceiveItemFailures{
		Files: []engine.ReceiveFileFailure{{Path: key, Kind: engine.ReceiveFileFailureCollision}},
	})
	tr.applyInventoryProgress(ret)
	if v := projectReceiveView(&tr); len(v.ItemFailures) != maxReceiveItemFailureViews || v.OmittedItemFailures != 1 {
		t.Fatalf("duplicate omission: %+v", v)
	}
}

func TestInventoryRefreshReplacesOnlyCheckpointFailures(t *testing.T) {
	tr := receiveTransferRecord{retention: engine.ReceiveRetentionCheckpoints}
	tr.itemFailures = projectReceiveItemFailures(engine.ReceiveItemFailures{
		Files: []engine.ReceiveFileFailure{{Path: "unavailable", Kind: engine.ReceiveFileFailureSourceUnavailable}},
	})
	ret := &retainedReceiveRecord{receiveProgress: receiveProgress{checkpoint: checkpointPresent}}
	var blocks recovery.BlockedItems
	for range maxReceiveItemFailureViews + 1 {
		blocks = append(blocks, recovery.BlockedItem{Reason: recovery.BlockedCheckpointInvalid})
	}
	ret.conflicts = filereview.New("", receivecontract.OperationID{1}, blocks)
	tr.applyInventoryProgress(ret)
	tr.applyInventoryProgress(ret)
	if v := projectReceiveView(&tr); len(v.ItemFailures) != maxReceiveItemFailureViews || v.OmittedItemFailures != 2 || v.ConflictPages.Total != len(blocks) {
		t.Fatalf("incorrect failure count: %+v", v)
	}
	ret.conflicts = filereview.Inventory{}
	tr.applyInventoryProgress(ret)
	if v := projectReceiveView(&tr); len(v.ItemFailures) != 1 || v.ItemFailures[0].Path != "unavailable" || v.OmittedItemFailures != 0 || v.ConflictPages.Total != 0 {
		t.Fatalf("stale failures after conflict resolution: %+v", v)
	}
}
