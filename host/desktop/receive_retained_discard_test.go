package desktop

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/recovery"
	"github.com/windshare/windshare/engine/relayconfig"
)

func TestDeliverySurvivesRetainedCleanup(t *testing.T) {
	root := t.TempDir()
	id := receivecontract.OperationID{0xb2}
	op := recovery.Operation{
		ID: id, State: recovery.OperationCleanupPending, Attention: recovery.AttentionUnclaimed,
		Retained: &recovery.RetainedMetadata{
			DestinationName: "archive", PhysicalName: "archive (2)", EntryKind: recovery.OperationKindDirectory,
			PublishedFiles: 2, PublishedBytes: 81, Delivery: &recovery.FinalizedDelivery{CountersExact: true},
		},
	}
	app := newApplication("restart", dependencies{
		close: func(context.Context) error { return nil }, log: func(string, any) {},
	})
	t.Cleanup(func() { _ = app.close() })
	app.discoveryRoot = root
	inventory, err := recovery.NewSnapshot([]recovery.Operation{op}, false)
	if err != nil {
		t.Fatal(err)
	}
	app.applyRetainedSnapshotLocked(root, inventory)
	check := func(attention string) {
		t.Helper()
		rows := app.projectReceivesLocked()
		if len(rows) != 1 {
			t.Fatalf("rows = %+v", rows)
		}
		v := rows[0]
		if v.State != ReceiveTransferCompleted || v.Attention != attention || v.OperationID != retainedViewID(root, id) ||
			!v.Retained || v.Destination != filepath.Join(root, "archive (2)") || v.PublishedFiles != 2 ||
			v.CompletedBytes != 81 || v.PublishedBytes != 81 || v.RestartReusableBytes != 0 ||
			!v.DiscoveryComplete || !v.CountersExact || v.CanResume || v.CanRedownload ||
			v.CanDiscard != (attention != "") || v.CanDismiss != (attention == "") {
			t.Fatalf("after restart/cleanup = %+v", v)
		}
	}
	check(string(recovery.AttentionUnclaimed))
	original := app.retainedOps[retainedViewID(root, id)]
	tr := newReceiveTransferFromRetained(original)
	tr.discardKind = receiveDiscardManual
	if tr.ownsOutputLifecycle() || projectReceiveView(tr).CanDiscard {
		t.Fatal("cleanup in flight reserved the download or allowed a duplicate retry")
	}
	app.settleRetainedDiscardLocked(original, "retry", recovery.DiscardReport{
		ID: id, Status: recovery.DiscardCleanupPending, Attention: recovery.AttentionCleanup,
	}, errors.New("sharing violation"))
	check(receiveAttentionCleanupPending)
	if err := app.receiveClearCompletedLocked(); err != nil {
		t.Fatal(err)
	}
	check(receiveAttentionCleanupPending)
	// A scan racing the retry can see an empty directory before its callback.
	app.applyRetainedSnapshotLocked(root, recovery.Snapshot{})
	app.settleRetainedDiscardLocked(original, "retry", recovery.DiscardReport{ID: id, Status: recovery.Discarded}, nil)
	check("")
	if err := app.receiveClearCompletedLocked(); err != nil || len(app.projectReceivesLocked()) != 0 {
		t.Fatalf("completed row did not become dismissible: %v", err)
	}
}

func TestDeliveryReviewRequiresFinalizationAndPreservesOmissions(t *testing.T) {
	id := receivecontract.OperationID{0xc4}
	app := &Application{}
	op := recovery.Operation{
		ID: id, State: recovery.OperationCleanupPending, Attention: recovery.AttentionUnclaimed,
		Retained: &recovery.RetainedMetadata{PublishedFiles: 1, PublishedBytes: 9},
	}
	root := t.TempDir()
	if view := app.projectRetainedViewLocked(retainedRecordFromOperation(root, op)); view.State != ReceiveTransferFailed {
		t.Fatalf("discard of an unfinished download claimed delivery: %+v", view)
	}
	op.Retained.Delivery = &recovery.FinalizedDelivery{SourceOmittedEntries: 2, CountersExact: true}
	restarted := app.projectRetainedViewLocked(retainedRecordFromOperation(root, op))
	tr := &receiveTransferRecord{receiveOpID: id, sourceOmittedEntries: 2,
		receiveProgress: receiveProgress{publishedFiles: 1, publishedBytes: 9, completedBytes: 9}}
	app.applyReceiveOutcomeLocked(tr, &engine.TaskResult[engine.ReceiveResult]{
		Outcome: engine.OutcomePartial,
		Value: engine.ReceiveResult{Recovery: engine.ReceiveRecoveryOutcome{
			Retention: engine.ReceiveRetentionCleanupReview, Reason: engine.ReceiveRecoverySourceOmitted,
		}},
	}, nil, nil)
	for _, v := range []ReceiveView{projectReceiveView(tr), restarted} {
		if v.State != ReceiveTransferPartial || v.SourceOmittedEntries != 2 || v.PublishedBytes != 9 ||
			v.Attention != string(recovery.AttentionUnclaimed) || !v.CanDiscard || v.CanResume || v.CanRedownload {
			t.Fatalf("partial delivery review = %+v", v)
		}
	}
}

func TestRetainedDiscardFailureSurvivesConcurrentRefresh(t *testing.T) {
	for _, tc := range []struct {
		name          string
		report        recovery.DiscardReport
		discardErr    error
		diskState     recovery.OperationState
		diskAttention recovery.AttentionReason
		wantErrorCode string
		wantAttention string
		wantBlocked   int
	}{
		{
			name: "cleanup pending with os lock error",
			report: recovery.DiscardReport{
				Status:    recovery.DiscardCleanupPending,
				Attention: recovery.AttentionCleanup,
				BlockedItems: []recovery.BlockedItem{{
					ArtifactPath: "locked.part",
					PathKnown:    true,
					Reason:       recovery.BlockedOwnedObjectUnknown,
				}},
			},
			discardErr:    errors.New("sharing violation"),
			diskState:     recovery.OperationCleanupPending,
			diskAttention: recovery.AttentionCleanup,
			wantErrorCode: "discard_cleanup_pending",
			wantAttention: receiveAttentionCleanupPending,
			wantBlocked:   1,
		},
		{
			name: "needs attention",
			report: recovery.DiscardReport{
				Status:    recovery.DiscardNeedsAttention,
				Attention: recovery.AttentionOperation,
			},
			diskState:     recovery.OperationNeedsAttention,
			diskAttention: recovery.AttentionOperation,
			wantErrorCode: "discard_needs_attention",
			wantAttention: string(recovery.AttentionOperation),
		},
		{
			name:          "transient os error",
			report:        recovery.DiscardReport{},
			discardErr:    errors.New("permission denied"),
			diskState:     recovery.OperationIncomplete,
			diskAttention: recovery.AttentionNone,
			wantErrorCode: "discard_failed",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			destRoot := t.TempDir()
			var opID, sentinelID, postFailureSentinelID receivecontract.OperationID
			opID[0] = 0xa1
			sentinelID[0] = 0xa2
			postFailureSentinelID[0] = 0xa3
			selection, _ := transfer.NewPathSelectionRules([]string{"archive"})

			var (
				mu             sync.Mutex
				discardCalls   int
				discardStarted = make(chan struct{})
				releaseDiscard = make(chan struct{})
				retainedOps    = []recovery.Operation{{
					ID:    opID,
					State: recovery.OperationIncomplete,
					Retained: &recovery.RetainedMetadata{
						DestinationName: "archive",
						EntryKind:       recovery.OperationKindDirectory,
						Selection:       &selection,
						StagedBytes:     4_096,
					},
				}}
			)
			app := newApplication("sess", dependencies{
				defaultFrontend: "https://front.example",
				load:            func() (relayconfig.Config, error) { return configured(), nil },
				close:           func(context.Context) error { return nil },
				log:             func(string, any) {},
				listRetainedReceives: func(_ context.Context, _ string) (recovery.Snapshot, error) {
					mu.Lock()
					defer mu.Unlock()
					out := make([]recovery.Operation, len(retainedOps))
					copy(out, retainedOps)
					return recovery.Snapshot{Operations: out}, nil
				},
				discardReceive: func(_ context.Context, _ string, id receivecontract.OperationID, _ receivecontract.DiscardPolicy) (recovery.DiscardReport, error) {
					mu.Lock()
					discardCalls++
					call := discardCalls
					mu.Unlock()
					if call == 1 {
						close(discardStarted)
						<-releaseDiscard
						mu.Lock()
						retainedOps[0].State = tc.diskState
						retainedOps[0].Attention = tc.diskAttention
						retainedOps[0].BlockedItems = tc.report.BlockedItems
						mu.Unlock()
						rep := tc.report
						rep.ID = id
						return rep, tc.discardErr
					}
					mu.Lock()
					retainedOps = retainedOps[1:]
					mu.Unlock()
					return recovery.DiscardReport{ID: id, Status: recovery.Discarded}, nil
				},
			})
			t.Cleanup(func() { _ = app.close() })

			if res := app.execute(Request{ID: "1", Command: "receive_refresh_retained", Receive: &ReceiveInput{Destination: destRoot}}); res.Error != nil {
				t.Fatalf("initial refresh: %+v", res.Error)
			}
			waitSnapshotCondition(t, app, func(s Snapshot) bool {
				return len(s.Receives) == 1 && s.Receives[0].OperationID == retainedViewID(destRoot, opID) && s.Receives[0].CanDiscard
			})

			if res := app.execute(Request{ID: "2", Command: "receive_discard", OperationID: retainedViewID(destRoot, opID)}); res.Error != nil {
				t.Fatalf("first discard: %+v", res.Error)
			}
			<-discardStarted

			// Discovery of another row must leave the discard in flight.
			mu.Lock()
			retainedOps = append(retainedOps, recovery.Operation{
				ID:    sentinelID,
				State: recovery.OperationIncomplete,
				Retained: &recovery.RetainedMetadata{
					DestinationName: "sentinel",
					EntryKind:       recovery.OperationKindFile,
				},
			})
			mu.Unlock()
			if res := app.execute(Request{ID: "3", Command: "receive_refresh_retained", Receive: &ReceiveInput{Destination: destRoot}}); res.Error != nil {
				t.Fatalf("concurrent refresh: %+v", res.Error)
			}
			midSnap := waitSnapshotCondition(t, app, func(s Snapshot) bool { return len(s.Receives) == 2 })
			for _, r := range midSnap.Receives {
				if r.OperationID == retainedViewID(destRoot, opID) && r.CanDiscard {
					t.Fatalf("in-flight discard must remain busy across concurrent refresh: %+v", r)
				}
			}
			// A duplicate/replayed discard while already in flight must be an
			// idempotent no-op without launching a second discardReceive worker.
			if res := app.execute(Request{ID: "4", Command: "receive_discard", OperationID: retainedViewID(destRoot, opID)}); res.Error != nil ||
				res.Snapshot == nil || res.Snapshot.Revision != midSnap.Revision {
				t.Fatalf("duplicate discard while in flight must be an unchanged-revision no-op, got %+v", res)
			}
			mu.Lock()
			inFlightCalls := discardCalls
			mu.Unlock()
			if inFlightCalls != 1 {
				t.Fatalf("duplicate discard spawned concurrent worker: discardCalls=%d, want 1", inFlightCalls)
			}

			close(releaseDiscard)
			settled := waitSnapshotCondition(t, app, func(s Snapshot) bool {
				for _, r := range s.Receives {
					if r.OperationID == retainedViewID(destRoot, opID) {
						return r.CanDiscard && r.CleanupError != nil && r.CleanupError.Code == tc.wantErrorCode
					}
				}
				return false
			})
			var target ReceiveView
			for _, r := range settled.Receives {
				if r.OperationID == retainedViewID(destRoot, opID) {
					target = r
				}
			}
			if target.Error != nil || target.CleanupScope != receiveCleanupScopeOutput ||
				target.Attention != tc.wantAttention || len(target.ItemFailures) != tc.wantBlocked {
				t.Fatalf("settled view after concurrent refresh = %+v", target)
			}

			// A subsequent refresh must preserve the unlocked error state and allow retry.
			mu.Lock()
			retainedOps = append(retainedOps, recovery.Operation{
				ID:    postFailureSentinelID,
				State: recovery.OperationIncomplete,
				Retained: &recovery.RetainedMetadata{
					DestinationName: "post-failure-sentinel",
					EntryKind:       recovery.OperationKindFile,
				},
			})
			mu.Unlock()
			if res := app.execute(Request{ID: "5", Command: "receive_refresh_retained", Receive: &ReceiveInput{Destination: destRoot}}); res.Error != nil {
				t.Fatalf("post-failure refresh: %+v", res.Error)
			}
			afterRefresh := waitSnapshotCondition(t, app, func(s Snapshot) bool { return len(s.Receives) == 3 })
			var refreshedTarget ReceiveView
			for _, r := range afterRefresh.Receives {
				if r.OperationID == retainedViewID(destRoot, opID) {
					refreshedTarget = r
				}
			}
			if !refreshedTarget.CanDiscard || refreshedTarget.Error != nil ||
				refreshedTarget.CleanupError == nil || refreshedTarget.CleanupError.Code != tc.wantErrorCode ||
				refreshedTarget.CleanupScope != receiveCleanupScopeOutput {
				t.Fatalf("view after post-failure refresh = %+v", refreshedTarget)
			}
			if res := app.execute(Request{ID: "6", Command: "receive_discard", OperationID: retainedViewID(destRoot, opID)}); res.Error != nil {
				t.Fatalf("retry discard after failure: %+v", res.Error)
			}
			waitSnapshotCondition(t, app, func(s Snapshot) bool {
				return len(s.Receives) == 2
			})
		})
	}
}

func TestRetainedDiscardTracksInFlightAcrossRootSwitch(t *testing.T) {
	dirA := t.TempDir()
	dirB := t.TempDir()
	// A copied checkpoint remains independent in its new directory.
	opA := receivecontract.OperationID{0xb1}
	opB := opA

	var (
		mu             sync.Mutex
		discardStarted = make(chan struct{})
		releaseDiscard = make(chan struct{})
		settledLogged  = make(chan map[string]any, 1)
		dirBScans      int
		discardCalls   int
		hasOpA         = true
		secondBScan    = make(chan struct{})
	)
	app := newApplication("sess", dependencies{
		defaultFrontend: "https://front.example",
		load:            func() (relayconfig.Config, error) { return configured(), nil },
		close:           func(context.Context) error { return nil },
		log: func(event string, data any) {
			if event == "host.receive_retained_discard_settled" {
				if fields, ok := data.(map[string]any); ok {
					select {
					case settledLogged <- fields:
					default:
					}
				}
			}
		},
		listRetainedReceives: func(_ context.Context, root string) (recovery.Snapshot, error) {
			mu.Lock()
			defer mu.Unlock()
			if sameDestinationRoot(root, dirA) {
				if !hasOpA {
					return recovery.Snapshot{}, nil
				}
				return recovery.Snapshot{Operations: []recovery.Operation{{
					ID:    opA,
					State: recovery.OperationIncomplete,
					Retained: &recovery.RetainedMetadata{
						DestinationName: "from-a",
						EntryKind:       recovery.OperationKindFile,
					},
				}}}, nil
			}
			dirBScans++
			if dirBScans == 2 {
				close(secondBScan)
			}
			return recovery.Snapshot{Operations: []recovery.Operation{{
				ID:    opB,
				State: recovery.OperationIncomplete,
				Retained: &recovery.RetainedMetadata{
					DestinationName: "from-b",
					EntryKind:       recovery.OperationKindFile,
				},
			}}}, nil
		},
		discardReceive: func(ctx context.Context, dir string, id receivecontract.OperationID, _ receivecontract.DiscardPolicy) (recovery.DiscardReport, error) {
			mu.Lock()
			discardCalls++
			mu.Unlock()
			close(discardStarted)
			if dir != dirA || id != opA {
				t.Errorf("discard routed to %q/%x", dir, id)
			}
			select {
			case <-releaseDiscard:
			case <-ctx.Done():
				return recovery.DiscardReport{}, ctx.Err()
			}
			mu.Lock()
			hasOpA = false
			mu.Unlock()
			return recovery.DiscardReport{ID: id, Status: recovery.Discarded}, nil
		},
	})
	t.Cleanup(func() { _ = app.close() })

	if res := app.execute(Request{ID: "1", Command: "receive_refresh_retained", Receive: &ReceiveInput{Destination: dirA}}); res.Error != nil {
		t.Fatalf("refresh dirA: %+v", res.Error)
	}
	waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return len(s.Receives) == 1 && s.Receives[0].OperationID == retainedViewID(dirA, opA)
	})

	if res := app.execute(Request{ID: "2", Command: "receive_discard", OperationID: retainedViewID(dirA, opA)}); res.Error != nil {
		t.Fatalf("discard opA: %+v", res.Error)
	}
	<-discardStarted

	// Switching dirA -> dirB -> dirA while discard is still in flight must keep
	// opA marked busy so a duplicate discard cannot race the active deletion.
	if res := app.execute(Request{ID: "3", Command: "receive_refresh_retained", Receive: &ReceiveInput{Destination: dirB}}); res.Error != nil {
		t.Fatalf("switch to dirB: %+v", res.Error)
	}
	both := func(s Snapshot) bool {
		if len(s.Receives) != 2 {
			return false
		}
		foundA, foundB := false, false
		for _, row := range s.Receives {
			switch row.OperationID {
			case retainedViewID(dirA, opA):
				foundA = !row.CanDiscard && row.DestinationRoot == dirA
			case retainedViewID(dirB, opB):
				foundB = row.CanDiscard && row.DestinationRoot == dirB
			}
		}
		return foundA && foundB
	}
	waitSnapshotCondition(t, app, both)
	if res := app.execute(Request{ID: "4", Command: "receive_refresh_retained", Receive: &ReceiveInput{Destination: dirA}}); res.Error != nil {
		t.Fatalf("switch back to dirA: %+v", res.Error)
	}
	backSnap := waitSnapshotCondition(t, app, both)
	if res := app.execute(Request{ID: "5", Command: "receive_discard", OperationID: retainedViewID(dirA, opA)}); res.Error != nil ||
		res.Snapshot == nil || res.Snapshot.Revision != backSnap.Revision {
		t.Fatalf("duplicate discard after root round-trip must be an unchanged-revision no-op, got %+v", res)
	}
	mu.Lock()
	callsDuringFlight := discardCalls
	mu.Unlock()
	if callsDuringFlight != 1 {
		t.Fatalf("duplicate discard after root round-trip spawned concurrent worker: discardCalls=%d, want 1", callsDuringFlight)
	}

	// Switch back to dirB before dirA's discard finishes; settlement must clear
	// in-flight state without mutating dirB or triggering a redundant scan of dirB.
	if res := app.execute(Request{ID: "6", Command: "receive_refresh_retained", Receive: &ReceiveInput{Destination: dirB}}); res.Error != nil {
		t.Fatalf("switch to dirB before settle: %+v", res.Error)
	}
	select {
	case <-secondBScan:
	case <-time.After(5 * time.Second):
		t.Fatal("second scan did not start")
	}
	waitSnapshotCondition(t, app, both)
	mu.Lock()
	scansBeforeSettle := dirBScans
	mu.Unlock()

	close(releaseDiscard)
	select {
	case fields := <-settledLogged:
		if changed, _ := fields["root_changed"].(bool); !changed {
			t.Fatalf("expected root_changed=true in settle log, got %+v", fields)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for root-changed retained discard settlement")
	}

	app.mu.Lock()
	remainingDiscards := len(app.retainedDiscards)
	app.mu.Unlock()
	if remainingDiscards != 0 {
		t.Fatalf("retainedDiscards not cleared after root-changed settlement: %d", remainingDiscards)
	}
	mu.Lock()
	scansAfterSettle := dirBScans
	mu.Unlock()
	if scansAfterSettle != scansBeforeSettle {
		t.Fatalf("dirB scans grew from %d to %d after unrelated dirA discard settled", scansBeforeSettle, scansAfterSettle)
	}
	if snap := app.snapshot(); len(snap.Receives) != 1 || snap.Receives[0].OperationID != retainedViewID(dirB, opB) {
		t.Fatalf("dirB retained view mutated by dirA discard settlement: %+v", snap.Receives)
	}
}

func TestRetainedDiscardCloseSkipsPostCloseSnapshot(t *testing.T) {
	destRoot := t.TempDir()
	var opID receivecontract.OperationID
	opID[0] = 0xc1

	var (
		mu              sync.Mutex
		discardStarted  = make(chan struct{})
		closingStarted  bool
		postCloseEvents []string
	)
	app := newApplication("sess", dependencies{
		defaultFrontend: "https://front.example",
		load:            func() (relayconfig.Config, error) { return configured(), nil },
		close:           func(context.Context) error { return nil },
		log: func(event string, _ any) {
			mu.Lock()
			defer mu.Unlock()
			if closingStarted && event == "host.receive_state" {
				postCloseEvents = append(postCloseEvents, event)
			}
		},
		listRetainedReceives: func(_ context.Context, _ string) (recovery.Snapshot, error) {
			return recovery.Snapshot{Operations: []recovery.Operation{{
				ID:    opID,
				State: recovery.OperationIncomplete,
				Retained: &recovery.RetainedMetadata{
					DestinationName: "closing-item",
					EntryKind:       recovery.OperationKindFile,
				},
			}}}, nil
		},
		discardReceive: func(ctx context.Context, _ string, id receivecontract.OperationID, policy receivecontract.DiscardPolicy) (recovery.DiscardReport, error) {
			close(discardStarted)
			<-ctx.Done()
			return recovery.DiscardReport{
				ID:        id,
				Status:    recovery.DiscardCleanupPending,
				Attention: recovery.AttentionCleanup,
			}, ctx.Err()
		},
	})

	if res := app.execute(Request{ID: "1", Command: "receive_refresh_retained", Receive: &ReceiveInput{Destination: destRoot}}); res.Error != nil {
		t.Fatalf("refresh: %+v", res.Error)
	}
	waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return len(s.Receives) == 1 && s.Receives[0].OperationID == retainedViewID(destRoot, opID)
	})
	if res := app.execute(Request{ID: "2", Command: "receive_discard", OperationID: retainedViewID(destRoot, opID)}); res.Error != nil {
		t.Fatalf("discard: %+v", res.Error)
	}
	<-discardStarted

	revBeforeClose := app.snapshot().Revision
	mu.Lock()
	closingStarted = true
	mu.Unlock()
	if err := app.close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	app.mu.Lock()
	revAfterClose := app.snapshotValue.Revision
	remainingDiscards := len(app.retainedDiscards)
	app.mu.Unlock()
	if remainingDiscards != 0 {
		t.Fatalf("retainedDiscards not cleaned up on close: %d", remainingDiscards)
	}
	if revAfterClose != revBeforeClose {
		t.Fatalf("snapshot revision advanced during close: before=%d after=%d", revBeforeClose, revAfterClose)
	}
	mu.Lock()
	logged := append([]string(nil), postCloseEvents...)
	mu.Unlock()
	if len(logged) != 0 {
		t.Fatalf("unexpected host.receive_state logs after close started: %v", logged)
	}
}
