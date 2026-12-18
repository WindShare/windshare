package desktop

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/recovery"
)

func TestResumeBeforeFileDiscoveryKeepsSavedProgress(t *testing.T) {
	const saved = 50 << 30
	const total = 2 * saved
	op := recovery.Operation{
		ID: receivecontract.OperationID{1}, State: recovery.OperationResumable,
		Retained: &recovery.RetainedMetadata{
			EntryKind: recovery.OperationKindFile, StagedBytes: saved, PartialTotalBytes: total,
		},
	}
	for _, outcome := range []engine.Outcome{engine.OutcomeCancelled, engine.OutcomeFailed} {
		t.Run(outcome.String(), func(t *testing.T) {
			app := &Application{}
			tr := newReceiveTransferFromRetained(retainedRecordFromOperation("downloads", op))
			task := newFakeReceiveTask("resume", tr.destinationRoot)
			tr.task, tr.activeAdmission = task, engine.ReceiveResumeExisting
			app.receives = map[string]*receiveTransferRecord{tr.id: tr}
			task.state.Operation = op.ID
			task.state.Progress = transfer.ReceiveProgressSnapshot{Discovery: transfer.DiscoveryOpen, CountersExact: true}
			check := func() ReceiveView {
				t.Helper()
				view := app.projectReceivesLocked()[0]
				if view.CompletedBytes != 0 || view.PendingResumeBytes != saved || view.RestartReusableBytes != saved ||
					view.DiscoveredBytes != total || !view.DiscoveryComplete || view.CheckpointProgress != checkpointPresent {
					t.Fatalf("lost saved progress before discovery: %+v", view)
				}
				return view
			}
			if v := check(); v.CanDiscard || !v.CanPause {
				t.Fatalf("unexpected live actions: %+v", v)
			}
			result := engine.TaskResult[engine.ReceiveResult]{Outcome: outcome}
			result.Value.Operation = op.ID
			result.Value.Recovery.Retention = engine.ReceiveRetentionCheckpoints
			result.Value.Recovery.Reason = engine.ReceiveRecoveryTransferFailure
			if outcome == engine.OutcomeCancelled {
				if err := app.receivePauseLocked(Request{OperationID: tr.id}); err != nil {
					t.Fatal(err)
				}
			} else {
				result.FailureClass = engine.FailureNetwork
				result.Err = errors.New("network unavailable")
			}
			task.finish(result)
			if v := check(); !v.CanDiscard || !v.CanRedownload || (v.State == ReceiveTransferPaused) != (outcome == engine.OutcomeCancelled) {
				t.Fatalf("wrong settlement: %+v", v)
			}
		})
	}
}

func TestResumeDiscoveryCannotInvalidateSavedProgress(t *testing.T) {
	const saved = 50 << 30
	const total = 2 * saved
	op := recovery.Operation{ID: receivecontract.OperationID{1}, State: recovery.OperationResumable,
		Retained: &recovery.RetainedMetadata{EntryKind: recovery.OperationKindFile, StagedBytes: saved, PartialTotalBytes: total}}
	tr := newReceiveTransferFromRetained(retainedRecordFromOperation("downloads", op))
	tr.activeAdmission = engine.ReceiveResumeExisting
	snap := engine.ReceiveSnapshot{Operation: op.ID, Progress: transfer.ReceiveProgressSnapshot{
		DiscoveredFiles: 1, DiscoveredBytes: total, CountersExact: true,
	}}
	for _, stage := range []transfer.DiscoveryStatus{transfer.DiscoveryOpen, transfer.DiscoveryComplete} {
		snap.Progress.Discovery = stage
		tr.applyOutputSnapshot(snap)
		if v := projectReceiveView(tr); v.CompletedBytes != 0 || v.displayBytes() != saved || v.DiscoveredBytes != total || !v.DiscoveryComplete {
			t.Fatalf("catalog alone erased saved progress: %+v", v)
		}
	}
	snap.Progress.Resume = transfer.ResumeProgress{Known: true, Pending: transfer.SavedProgress{StagedBytes: saved}}
	tr.applyOutputSnapshot(snap)
	if v := projectReceiveView(tr); v.CompletedBytes != 0 || v.PendingResumeBytes != saved || v.RestartReusableBytes != 0 || !v.DiscoveryComplete {
		t.Fatalf("pending bytes cannot certify reuse: %+v", v)
	}
	snap.Progress.Resume.Pending = transfer.SavedProgress{}
	tr.applyOutputSnapshot(snap)
	if v := projectReceiveView(tr); v.displayBytes() != 0 || v.CheckpointProgress == checkpointEmpty {
		t.Fatalf("lost checkpoint must withdraw credit without authorizing discard: %+v", v)
	}
	snap.Progress.VerifiedBytes, snap.Progress.RestartReusableBytes = saved, saved
	tr.applyOutputSnapshot(snap)
	if v := projectReceiveView(tr); v.CompletedBytes != saved || v.PendingResumeBytes != 0 || v.RestartReusableBytes != saved {
		t.Fatalf("double-counted recovered ranges: %+v", v)
	}
}

func TestFolderResumeProjectsOnlyOutstandingHistory(t *testing.T) {
	const gb = 1 << 30
	op := recovery.Operation{ID: receivecontract.OperationID{1}, State: recovery.OperationResumable,
		Retained: &recovery.RetainedMetadata{EntryKind: recovery.OperationKindDirectory,
			PublishedFiles: 1, PublishedBytes: 10 * gb, StagedBytes: 50 * gb}}
	tr := newReceiveTransferFromRetained(retainedRecordFromOperation("downloads", op))
	tr.activeAdmission = engine.ReceiveResumeExisting
	snap := engine.ReceiveSnapshot{Operation: op.ID}
	p := &snap.Progress
	p.Discovery, p.CountersExact = transfer.DiscoveryOpen, true
	p.Resume = transfer.ResumeProgress{Known: true, Pending: transfer.SavedProgress{
		PublishedFiles: 1, PublishedBytes: 10 * gb, StagedBytes: 50 * gb}}
	check := func(displayed, completed, published, reusable uint64) {
		t.Helper()
		// A host can re-project a snapshot or miss intermediate notifications.
		for range 2 {
			tr.applyOutputSnapshot(snap)
			v := projectReceiveView(tr)
			if v.displayBytes() != displayed*gb || v.CompletedBytes != completed*gb || v.PublishedBytes != published*gb ||
				v.RestartReusableBytes != reusable*gb || v.PublishedFiles != 1 {
				t.Fatalf("want %d displayed, %d completed, %d published, %d reusable, got %+v", displayed, completed, published, reusable, v)
			}
		}
	}
	p.DiscoveredFiles, p.DiscoveredBytes = 1, 10*gb
	check(60, 0, 10, 0)
	p.PublishedFiles, p.PublishedBytes, p.PreviouslyPublishedBytes = 1, 10*gb, 10*gb
	p.Resume.Pending = transfer.SavedProgress{StagedBytes: 50 * gb}
	check(60, 10, 10, 0)
	p.DiscoveredFiles, p.DiscoveredBytes, p.Discovery = 3, 110*gb, transfer.DiscoveryComplete
	p.Resume.Pending.StagedBytes = 20 * gb
	p.VerifiedBytes, p.RestartReusableBytes = 30*gb, 30*gb
	check(60, 40, 10, 30)
	p.VerifiedBytes += 5 * gb
	p.NewlyVerifiedBytes = 5 * gb
	check(65, 45, 10, 30)
	p.Resume.Pending = transfer.SavedProgress{}
	check(45, 45, 10, 30)
}

func TestDiscardDuringResumePreservesUnvisitedReceipts(t *testing.T) {
	tr := &receiveTransferRecord{receiveOpID: receivecontract.OperationID{1}, retention: engine.ReceiveRetentionCheckpoints,
		activeAdmission: engine.ReceiveResumeExisting}
	snap := engine.ReceiveSnapshot{Operation: tr.receiveOpID, Result: &engine.TaskResult[engine.ReceiveResult]{}}
	snap.Result.Value.Recovery.Retention = engine.ReceiveRetentionDiscarded
	snap.Progress.Resume = transfer.ResumeProgress{Known: true, Pending: transfer.SavedProgress{
		PublishedFiles: 1, PublishedBytes: 7, StagedBytes: 50}}
	tr.applyOutputSnapshot(snap)
	if v := projectReceiveView(tr); v.CompletedBytes != 7 || v.PendingResumeBytes != 0 || v.PublishedFiles != 1 || v.PublishedBytes != 7 || v.RestartReusableBytes != 0 {
		t.Fatalf("discard must keep only delivery receipts: %+v", v)
	}
}

func TestDiscardBeforeJournalAdmissionKeepsKnownDeliveries(t *testing.T) {
	id := receivecontract.OperationID{1}
	tr := newReceiveTransferFromRetained(retainedRecordFromOperation("downloads", recovery.Operation{
		ID: id, State: recovery.OperationResumable,
		Retained: &recovery.RetainedMetadata{PublishedFiles: 1, PublishedBytes: 7, StagedBytes: 50},
	}))
	tr.activeAdmission = engine.ReceiveResumeExisting
	snap := engine.ReceiveSnapshot{Operation: id, Result: &engine.TaskResult[engine.ReceiveResult]{}}
	snap.Result.Value.Recovery.Retention = engine.ReceiveRetentionDiscarded
	tr.applyOutputSnapshot(snap)
	v := projectReceiveView(tr)
	if v.CompletedBytes != 7 || v.PendingResumeBytes != 0 || v.PublishedFiles != 1 || v.PublishedBytes != 7 || v.RestartReusableBytes != 0 {
		t.Fatalf("early discard must preserve prior delivery without retaining partials: %+v", v)
	}
}

func TestInterruptedResumePreservesOnlyRetainedHints(t *testing.T) {
	const saved = 50 << 30
	for _, retention := range []engine.ReceiveProgressRetention{engine.ReceiveRetentionCheckpoints, engine.ReceiveRetentionDiscarded} {
		op := recovery.Operation{ID: receivecontract.OperationID{1}, State: recovery.OperationResumable,
			Retained: &recovery.RetainedMetadata{EntryKind: recovery.OperationKindFile, StagedBytes: saved, PartialTotalBytes: 2 * saved}}
		tr := newReceiveTransferFromRetained(retainedRecordFromOperation("downloads", op))
		tr.activeAdmission = engine.ReceiveResumeExisting
		snap := engine.ReceiveSnapshot{Operation: op.ID, Progress: transfer.ReceiveProgressSnapshot{
			Discovery: transfer.DiscoveryOpen, DiscoveredFiles: 1, DiscoveredBytes: 2 * saved,
			Resume: transfer.ResumeProgress{Known: true, Pending: transfer.SavedProgress{StagedBytes: saved}},
		}}
		tr.applyOutputSnapshot(snap)
		if v := projectReceiveView(tr); v.displayBytes() != saved || v.CompletedBytes != 0 || !v.DiscoveryComplete {
			t.Fatalf("lost stable file total during resume: %+v", v)
		}
		snap.Result = &engine.TaskResult[engine.ReceiveResult]{Outcome: engine.OutcomeCancelled}
		snap.Result.Value.Recovery.Retention = retention
		tr.applyOutputSnapshot(snap)
		v := projectReceiveView(tr)
		if retention == engine.ReceiveRetentionCheckpoints {
			if v.CompletedBytes != 0 || v.PendingResumeBytes != saved || v.CheckpointProgress != checkpointPresent {
				t.Fatalf("interruption certified loss: %+v", v)
			}
		} else if v.displayBytes() != 0 {
			t.Fatalf("retired output still advertised: %+v", v)
		}
	}
}

func TestIdleInventoryReplacesProgressOnlyWithMatchingEvidence(t *testing.T) {
	const root = "downloads"
	id := receivecontract.OperationID{1}
	tr := &receiveTransferRecord{id: "row", destinationRoot: root, receiveOpID: id, state: ReceiveTransferPaused,
		retention: engine.ReceiveRetentionCheckpoints}
	app := &Application{receives: map[string]*receiveTransferRecord{tr.id: tr}}
	op := recovery.Operation{ID: id, State: recovery.OperationResumable, Retained: &recovery.RetainedMetadata{
		StagedBytes: 500, PublishedFiles: 2, PublishedBytes: 100,
	}}
	refresh := func(dir string) {
		app.applyRetainedSnapshotLocked(dir, recovery.Snapshot{Operations: []recovery.Operation{op}})
	}
	check := func(saved, files uint64, progress CheckpointProgress) {
		t.Helper()
		v := projectReceiveView(tr)
		if v.displayBytes() != saved || v.CompletedBytes != v.PublishedBytes || v.RestartReusableBytes != saved-v.PublishedBytes || v.PublishedFiles != files || v.CheckpointProgress != progress {
			t.Fatalf("want %d saved, %d delivered, %s, got %+v", saved, files, progress, v)
		}
	}
	check(0, 0, checkpointUnknown)
	refresh(root)
	check(600, 2, checkpointPresent)
	op.Retained.StagedBytes = 20
	refresh("another-root")
	check(600, 2, checkpointPresent)
	op.Running = true
	refresh(root)
	check(600, 2, checkpointPresent)
	op.Running = false
	tr.admitting = true
	refresh(root)
	check(600, 2, checkpointPresent)
	tr.admitting = false
	refresh(root)
	check(120, 2, checkpointPresent)
	op.Retained = nil
	refresh(root)
	check(120, 2, checkpointPresent)
	op.Retained = &recovery.RetainedMetadata{PublishedFiles: 1}
	refresh(root)
	check(0, 1, checkpointPresent)
	op.State = recovery.OperationIncomplete
	op.Retained = &recovery.RetainedMetadata{}
	refresh(root)
	check(0, 0, checkpointEmpty)
	app.reconcileRetainedOperationsLocked(root, receivecontract.OperationID{2})
	check(0, 0, checkpointEmpty)
	app.reconcileRetainedOperationsLocked(root, id)
	check(0, 0, checkpointUnknown)
	refresh(root)
	check(0, 0, checkpointEmpty)
	op.Running = true
	refresh(root)
	check(0, 0, checkpointUnknown)
	op.Running = false
	refresh(root)
	check(0, 0, checkpointEmpty)
	app.applyRetainedSnapshotLocked("another-root", recovery.Snapshot{})
	check(0, 0, checkpointEmpty)
	app.applyRetainedSnapshotLocked(root, recovery.Snapshot{})
	check(0, 0, checkpointUnknown)
}

func TestPausedReceiveAdoptsExternalDeliveryOnRefresh(t *testing.T) {
	root := t.TempDir()
	id := receivecontract.OperationID{3}
	share := catalog.ShareInstance{7}
	rules, err := transfer.NewPathSelectionRules([]string{"archive"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		delivery recovery.FinalizedDelivery
		want     ReceiveTransferState
	}{
		{"complete", recovery.FinalizedDelivery{CountersExact: true}, ReceiveTransferCompleted},
		{"source omissions", recovery.FinalizedDelivery{SourceOmittedEntries: 2}, ReceiveTransferPartial},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr := &receiveTransferRecord{
				id: "existing", sessionID: "live", shareInstance: share, selectionRules: rules,
				receiveOpID: id, destinationRoot: root, state: ReceiveTransferPaused,
				canRetry: true, retention: engine.ReceiveRetentionCheckpoints,
				receiveProgress: receiveProgress{completedBytes: 20, restartReusableBytes: 20, checkpoint: checkpointPresent},
				discoveredBytes: 50, countersExact: !tc.delivery.CountersExact,
				discardPrompt: &DiscardPrompt{RequestID: "old"}, err: &Failure{Code: "interrupted"},
				hasSourceDrift: true, itemFailures: receiveItemFailures{other: receiveFailureList{items: []ReceiveItemFailureView{{}}, omitted: 1}},
			}
			app := &Application{receives: map[string]*receiveTransferRecord{tr.id: tr}, deps: dependencies{log: func(string, any) {}}}
			op := recovery.Operation{
				ID: id, State: recovery.OperationCleanupPending, Attention: recovery.AttentionUnclaimed,
				Retained: &recovery.RetainedMetadata{
					ShareInstance: share, EntryKind: recovery.OperationKindDirectory, PhysicalName: "archive (2)",
					PublishedFiles: 2, PublishedBytes: 100, Delivery: &tc.delivery,
				},
			}
			inventory, err := recovery.NewSnapshot([]recovery.Operation{op}, false)
			if err != nil {
				t.Fatal(err)
			}
			app.applyRetainedSnapshotLocked(root, inventory)
			rows := app.projectReceivesLocked()
			if len(rows) != 1 || rows[0].OperationID != "existing" || rows[0].SessionID != "live" || rows[0].Retained {
				t.Fatalf("lost the original transfer: %+v", rows)
			}
			restarted := (&Application{}).projectRetainedViewLocked(retainedRecordFromOperation(root, op))
			for _, v := range []ReceiveView{rows[0], restarted} {
				if v.State != tc.want || v.Attention != string(recovery.AttentionUnclaimed) ||
					v.Destination != filepath.Join(root, "archive (2)") || v.PublishedFiles != 2 || v.DiscoveredFiles != 2 ||
					v.PublishedBytes != 100 || v.CompletedBytes != 100 || v.DiscoveredBytes != 100 ||
					!v.DiscoveryComplete || v.CountersExact != tc.delivery.CountersExact ||
					v.SourceOmittedEntries != tc.delivery.SourceOmittedEntries {
					t.Fatalf("incorrect delivery: %+v", v)
				}
				if !v.CanDiscard || v.CanDismiss || v.CanResume || v.CanRedownload || v.DiscardPrompt != nil ||
					v.CheckpointProgress != checkpointUnknown || v.RestartReusableBytes != 0 || v.UnverifiedBytes != 0 ||
					v.Error != nil || v.HasSourceDrift || len(v.ItemFailures) != 0 || v.OmittedItemFailures != 0 {
					t.Fatalf("stale attempt or cleanup actions: %+v", v)
				}
			}
			// A later cleanup retry can change the remedy without reclaiming the selection.
			inventory.Operations[0].Attention = recovery.AttentionCleanup
			app.applyRetainedSnapshotLocked(root, inventory)
			if v := projectReceiveView(tr); v.State != tc.want || v.Attention != receiveAttentionCleanupPending || !v.CanDiscard {
				t.Fatalf("cleanup change lost or invalidated delivery: %+v", v)
			}
			handled, err := app.deduplicateReceiveDownloadLocked("new", tr.sessionID, nil, share, tr.capability, tr.connectivity, root, rules)
			if handled || err != nil {
				t.Fatalf("delivered selection still reserved: handled=%t, err=%v", handled, err)
			}
		})
	}
}

func TestCheckpointEmptyRequiresCurrentIdleInventory(t *testing.T) {
	const root = "downloads"
	first := make(chan struct{})
	release := make(chan struct{})
	op := recovery.Operation{ID: receivecontract.OperationID{1}, State: recovery.OperationIncomplete,
		Retained: &recovery.RetainedMetadata{}}
	empty := recovery.Snapshot{Operations: []recovery.Operation{op}}
	app := newApplication("scan", dependencies{
		log:   func(string, any) {},
		close: func(context.Context) error { return nil },
		listRetainedReceives: func(ctx context.Context, _ string) (recovery.Snapshot, error) {
			select {
			case <-first:
				return recovery.Snapshot{}, errors.New("read failed")
			default:
				close(first)
				select {
				case <-release:
					return empty, nil
				case <-ctx.Done():
					return recovery.Snapshot{}, ctx.Err()
				}
			}
		},
	})
	t.Cleanup(func() { _ = app.close() })
	app.mu.Lock()
	app.discoveryRoot = root
	app.applyRetainedSnapshotLocked(root, empty)
	tr := app.claimRetainedLocked(app.retainedOps[retainedViewID(root, op.ID)])
	tr.state = ReceiveTransferPaused
	app.receives[tr.id] = tr
	app.scheduleRetainedRefreshLocked()
	app.mu.Unlock()
	<-first
	pending := app.snapshot().Receives[0]
	app.mu.Lock()
	app.scheduleRetainedRefreshLocked()
	app.mu.Unlock()
	close(release)
	app.work.Wait()
	failed := app.snapshot().Receives[0]
	for _, v := range []ReceiveView{pending, failed} {
		if !v.CanDiscard || v.CheckpointProgress != checkpointUnknown {
			t.Fatalf("stale zero authorized discard: %+v", v)
		}
	}
}

func TestReceiveSettlementReconcilesUnrelatedCheckpointsAtomically(t *testing.T) {
	const root = "downloads"
	inventory := func(saved uint64) recovery.Snapshot {
		var snap recovery.Snapshot
		for _, id := range []receivecontract.OperationID{{1}, {2}} {
			snap.Operations = append(snap.Operations, recovery.Operation{
				ID: id, State: recovery.OperationIncomplete, Retained: &recovery.RetainedMetadata{StagedBytes: saved},
			})
		}
		return snap
	}
	for _, tc := range []struct {
		name    string
		saved   uint64
		scanErr error
		want    CheckpointProgress
	}{
		{"unchanged", 0, nil, checkpointEmpty},
		{"external progress", 512, nil, checkpointPresent},
		{"unreadable", 0, errors.New("read failed"), checkpointUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := newApplication("settle", dependencies{
				log:   func(string, any) {},
				close: func(context.Context) error { return nil },
				listRetainedReceives: func(context.Context, string) (recovery.Snapshot, error) {
					return inventory(tc.saved), tc.scanErr
				},
			})
			t.Cleanup(func() { _ = app.close() })
			app.mu.Lock()
			app.discoveryRoot = root
			app.applyRetainedSnapshotLocked(root, inventory(0))
			owned := app.claimRetainedLocked(app.retainedOps[retainedViewID(root, receivecontract.OperationID{1})])
			owned.state = ReceiveTransferPaused
			app.receives[owned.id] = owned
			task := newFakeReceiveTask("done", root)
			app.receives["done"] = &receiveTransferRecord{id: "done", destinationRoot: root, task: task}
			task.finish(engine.TaskResult[engine.ReceiveResult]{Outcome: engine.OutcomeSuccess})
			// Holding the host lock fixes the first snapshot between settlement
			// and publication of the scan, regardless of goroutine scheduling.
			pending := app.snapshotLocked()
			app.mu.Unlock()
			app.work.Wait()
			app.mu.Lock()
			settled := app.snapshotValue
			app.mu.Unlock()
			check := func(s Snapshot, want CheckpointProgress, saved uint64) {
				t.Helper()
				if len(s.Receives) != 3 {
					t.Fatalf("expected one completed and two idle rows, got %+v", s.Receives)
				}
				for _, v := range s.Receives {
					if v.OperationID == "done" {
						continue
					}
					if !v.CanDiscard || v.CheckpointProgress != want || v.displayBytes() != saved {
						t.Fatalf("want %q and %d saved bytes on unrelated row, got %+v", want, saved, v)
					}
				}
			}
			check(pending, checkpointEmpty, 0)
			check(settled, tc.want, tc.saved)
			if tc.want == checkpointEmpty && settled.Revision != pending.Revision {
				t.Fatalf("unchanged inventory advanced revision %d -> %d", pending.Revision, settled.Revision)
			}
		})
	}
}

func TestStaleEmptyDiscardRequiresConfirmationForSameOperation(t *testing.T) {
	for _, tc := range []struct {
		name, command string
		owned         bool
	}{
		{"retained", "receive_discard", false},
		{"owned", "receive_discard", true},
		{"redownload", "receive_redownload", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const root = "downloads"
			const saved = 50 << 30
			id := receivecontract.OperationID{1}
			inventory := func(bytes uint64) recovery.Snapshot {
				return recovery.Snapshot{Operations: []recovery.Operation{{
					ID: id, State: recovery.OperationIncomplete,
					Retained: &recovery.RetainedMetadata{StagedBytes: bytes},
				}}}
			}
			var policies []receivecontract.DiscardPolicy
			started := false
			retired := false
			app := newApplication("discard", dependencies{
				log:   func(string, any) {},
				close: func(context.Context) error { return nil },
				listRetainedReceives: func(context.Context, string) (recovery.Snapshot, error) {
					if retired {
						return recovery.Snapshot{}, nil
					}
					return inventory(saved), nil
				},
				discardReceive: func(_ context.Context, dir string, target receivecontract.OperationID, policy receivecontract.DiscardPolicy) (recovery.DiscardReport, error) {
					if dir != root || target != id {
						t.Errorf("wrong target %s/%x", dir, target)
					}
					policies = append(policies, policy)
					if policy == receivecontract.DiscardAllowProgressLoss {
						retired = true
						return recovery.DiscardReport{ID: id, Status: recovery.Discarded}, nil
					}
					return recovery.DiscardReport{ID: id, Status: recovery.DiscardProgressAtRisk}, nil
				},
				startReceive: func(_ context.Context, req engine.ReceiveRequest, _ receiveSessionHandle) (receiveTaskHandle, error) {
					started = true
					if !retired || req.Admission != engine.ReceiveRedownload {
						t.Error("fresh download before retirement")
					}
					return nil, errors.New("test stopped before network")
				},
			})
			t.Cleanup(func() { _ = app.close() })
			app.mu.Lock()
			app.discoveryRoot = root
			app.applyRetainedSnapshotLocked(root, inventory(0))
			if tc.owned {
				tr := app.claimRetainedLocked(app.retainedOps[retainedViewID(root, id)])
				tr.id = "download"
				tr.state = ReceiveTransferPaused
				tr.canRetry = true
				tr.continuation = ReceiveContinuationReady
				app.receives[tr.id] = tr
			}
			app.mu.Unlock()
			before := app.snapshot().Receives[0]
			request := Request{ID: "click", Command: tc.command, OperationID: before.OperationID,
				Discard: &DiscardIntent{ReceiveOperationID: before.ReceiveOperationID, Policy: receivecontract.DiscardIfNoProgress}}
			if before.CheckpointProgress != checkpointEmpty || !before.CanDiscard {
				t.Fatalf("initial: %+v", before)
			}
			submit := func(r Request) {
				t.Helper()
				if msg := app.execute(r); msg.Error != nil {
					t.Fatal(msg.Error)
				}
				app.work.Wait()
			}
			submit(request)
			submit(request)
			rows := app.snapshot().Receives
			if len(rows) != 1 || started || retired || len(policies) != 1 || policies[0] != receivecontract.DiscardIfNoProgress {
				t.Fatalf("before confirmation: %+v, policies=%v started=%t retired=%t", rows, policies, started, retired)
			}
			row := rows[0]
			if row.DiscardPrompt == nil || row.DiscardPrompt.RequestID != request.ID || row.DiscardPrompt.Command != tc.command ||
				row.State != before.State || row.ReceiveOperationID != before.ReceiveOperationID || !row.CanDiscard ||
				row.CanResume != before.CanResume || row.CanRedownload != before.CanRedownload || row.CleanupError != nil ||
				row.RestartReusableBytes != saved || row.CheckpointProgress != checkpointPresent {
				t.Fatalf("did not preserve refreshed task while awaiting confirmation: %+v", row)
			}
			confirmed := request
			confirmed.Discard = &DiscardIntent{ReceiveOperationID: row.ReceiveOperationID, Policy: receivecontract.DiscardAllowProgressLoss}
			if msg := app.execute(confirmed); msg.Error == nil || msg.Error.Code != "request_id_conflict" {
				t.Fatalf("replay changed discard policy: %+v", msg)
			}
			stale := confirmed
			stale.ID = "stale"
			stale.Discard = &DiscardIntent{ReceiveOperationID: "another-operation", Policy: receivecontract.DiscardAllowProgressLoss}
			if msg := app.execute(stale); msg.Error == nil || msg.Error.Code != "receive_discard_target_changed" {
				t.Fatalf("accepted wrong operation: %+v", msg)
			}
			confirmed.ID = "confirmed"
			submit(confirmed)
			submit(confirmed)
			if !retired || len(policies) != 2 || policies[1] != receivecontract.DiscardAllowProgressLoss || started != (tc.command == "receive_redownload") {
				t.Fatalf("after confirmation: policies=%v started=%t retired=%t", policies, started, retired)
			}
			for _, v := range app.snapshot().Receives {
				if !started || v.DiscardPrompt != nil {
					t.Fatalf("stale prompt or task: %+v", v)
				}
			}
		})
	}
}

// Synchronous inventory injection exercises the same task binding as a background scan.
func (a *Application) applyRetainedSnapshotLocked(root string, snap recovery.Snapshot) {
	a.discoveryRoot = root
	a.retainedScanSeq++
	a.applyRetainedScanLocked(root, true, a.recoveryTargetsLocked(root, nil), snap)
}
