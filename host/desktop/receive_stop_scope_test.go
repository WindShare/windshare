package desktop

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/link"
	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/recovery"
)

func stopScopeLinks(t *testing.T) (link.Link, link.Link) {
	t.Helper()
	url, _, _ := testReceiveLinks(t)
	a, err := engine.ResolveReceiveLink(engine.ReceiveLinkInput{URL: url})
	if err != nil {
		t.Fatal(err)
	}
	ab := a
	ab.Relays = []string{a.Relays[0], "https://b.example"}
	return a, ab
}

func TestRelayStopKeepsEngineRetainedCheckpointForAnotherLink(t *testing.T) {
	a, ab := stopScopeLinks(t)
	instance := catalog.ShareInstance{1}
	operation := receivecontract.OperationID{2}
	var discards atomic.Int32
	app := newApplication("scope", dependencies{
		log:   func(string, any) {},
		close: func(context.Context) error { return nil },
		discardReceive: func(context.Context, string, receivecontract.OperationID, receivecontract.DiscardPolicy) (recovery.DiscardReport, error) {
			discards.Add(1)
			return recovery.DiscardReport{Status: recovery.Discarded}, nil
		},
	})
	t.Cleanup(func() { _ = app.close() })
	task := newFakeReceiveTask("resume", t.TempDir())
	tr := &receiveTransferRecord{id: "resume", task: task, capability: a, state: ReceiveTransferDownloading}
	task.finish(engine.TaskResult[engine.ReceiveResult]{
		Outcome: engine.OutcomeFailed, FailureClass: engine.FailureNetwork,
		Err: engine.ReceiveFailure{Code: engine.ReceiveFailureShareStopped},
		Value: engine.ReceiveResult{
			Operation: operation, ShareInstance: instance,
			OriginalScope: receivecontract.NewRecoveryScope(ab), LinkScope: receivecontract.NewRecoveryScope(a),
			Recovery: engine.ReceiveRecoveryOutcome{
				ShareStop: engine.ReceiveShareStopRelays, Retention: engine.ReceiveRetentionCheckpoints,
				Reason: engine.ReceiveRecoveryTransferFailure,
			},
			Transfer: transfer.JobResult{Progress: transfer.ReceiveProgressSnapshot{RestartReusableBytes: 512, VerifiedBytes: 512}},
		},
	})
	app.mu.Lock()
	app.receives[tr.id] = tr
	app.applyReceiveTaskSnapshotLocked(tr, task, task.Snapshot())
	app.mu.Unlock()
	app.work.Wait()
	view := projectReceiveView(tr)
	if discards.Load() != 0 || app.isShareInstanceStoppedLocked(instance) || view.Continuation != ReceiveContinuationReopenNeeded ||
		view.CanResume || view.CanRedownload || !view.CanDiscard || view.RestartReusableBytes != 512 {
		t.Fatalf("narrow link overrode recovery: discards=%d view=%+v", discards.Load(), view)
	}

	reopened := &receiveSessionRecord{id: "wider", capability: ab, hasCapability: true, handle: newFakeReceiveSession(nil)}
	app.mu.Lock()
	app.applyReceiveSessionSnapshotLocked(reopened, engine.ReceiveSessionSnapshot{State: engine.ReceiveSessionConnected, ShareInstance: instance})
	app.mu.Unlock()
	if view = projectReceiveView(tr); !view.CanResume || tr.receiveOpID != operation || tr.sessionID != reopened.id ||
		!receivecontract.NewRecoveryScope(tr.capability).Covers(tr.originalScope) {
		t.Fatalf("new session did not restore resume for the same operation: %+v", view)
	}
}

func TestInitialStopEvaluatesOriginalScopeOnRetainedRefresh(t *testing.T) {
	a, ab := stopScopeLinks(t)
	narrow, wide := receivecontract.NewRecoveryScope(a), receivecontract.NewRecoveryScope(ab)
	instance := catalog.ShareInstance{1}
	var calls atomic.Int32
	var scans atomic.Int32
	root := t.TempDir()
	app := newApplication("scope", dependencies{
		log:   func(string, any) {},
		close: func(context.Context) error { return nil },
		listRetainedReceives: func(context.Context, string) (recovery.Snapshot, error) {
			scans.Add(1)
			var operations []recovery.Operation
			for i, scope := range []receivecontract.RecoveryScope{narrow, wide, {}} {
				if i == 0 && calls.Load() != 0 {
					continue
				}
				operations = append(operations, recovery.Operation{
					ID: receivecontract.OperationID{byte(i + 1)}, State: recovery.OperationResumable,
					Retained: &recovery.RetainedMetadata{RecoveryScope: scope, ShareInstance: instance, StagedBytes: 512},
				})
			}
			return recovery.Snapshot{Operations: operations}, nil
		},
		discardReceive: func(_ context.Context, dir string, id receivecontract.OperationID, _ receivecontract.DiscardPolicy) (recovery.DiscardReport, error) {
			if dir != root || id != (receivecontract.OperationID{1}) {
				t.Errorf("unexpected discard %s %x", dir, id)
			}
			calls.Add(1)
			return recovery.DiscardReport{ID: id, Status: recovery.Discarded}, nil
		},
	})
	t.Cleanup(func() { _ = app.close() })
	app.discoveryRoot = root
	rec := &receiveSessionRecord{capability: a, hasCapability: true}
	app.mu.Lock()
	app.applyReceiveSessionSnapshotLocked(rec, engine.ReceiveSessionSnapshot{State: engine.ReceiveSessionFailed})
	app.mu.Unlock()
	app.work.Wait()
	if scans.Load() != 0 {
		t.Fatal("an unconfirmed failure scanned the destination")
	}
	stop := engine.ReceiveSessionSnapshot{State: engine.ReceiveSessionStopped, Stop: engine.ReceiveStopEvidence{Source: engine.ReceiveShareStopRelays, Scope: narrow}}
	app.mu.Lock()
	app.applyReceiveSessionSnapshotLocked(rec, stop)
	app.applyReceiveSessionSnapshotLocked(rec, stop)
	app.mu.Unlock()
	app.work.Wait()
	if calls.Load() != 1 || len(app.retainedOps) != 2 || len(app.pendingRetainedStops) != 0 || app.isShareInstanceStoppedLocked(instance) {
		t.Fatalf("discards=%d retained=%d pending=%d", calls.Load(), len(app.retainedOps), len(app.pendingRetainedStops))
	}
}

func TestCheckpointLogsCorrelateStopWithPhysicalOutcome(t *testing.T) {
	a, ab := stopScopeLinks(t)
	narrow, wide := receivecontract.NewRecoveryScope(a), receivecontract.NewRecoveryScope(ab)
	instance := catalog.ShareInstance{5}
	paused, historical := receivecontract.OperationID{1}, receivecontract.OperationID{2}
	decisions := make(map[string]map[string]any)
	var settled map[string]any
	app := newApplication("scope", dependencies{
		close: func(context.Context) error { return nil },
		log: func(event string, data any) {
			switch event {
			case "host.receive_stopped_checkpoint_decision":
				fields := data.(map[string]any)
				decisions[fields["operation"].(string)] = fields
			case "host.receive_retained_discard_settled":
				settled = data.(map[string]any)
			}
		},
		discardReceive: func(_ context.Context, _ string, id receivecontract.OperationID, _ receivecontract.DiscardPolicy) (recovery.DiscardReport, error) {
			return recovery.DiscardReport{ID: id, Status: recovery.DiscardCleanupPending}, errors.New("private-path")
		},
	})
	t.Cleanup(func() { _ = app.close() })
	app.receives["paused"] = &receiveTransferRecord{
		id: "paused", shareInstance: instance, receiveOpID: paused, originalScope: wide,
		state: ReceiveTransferPaused, retention: engine.ReceiveRetentionCheckpoints,
	}
	app.retainedOps = map[string]*retainedReceiveRecord{
		"historical": {id: "historical", opID: historical, shareInstance: instance, originalScope: narrow, state: recovery.OperationResumable},
		"unrelated":  {id: "unrelated", opID: receivecontract.OperationID{3}, shareInstance: catalog.ShareInstance{6}, state: recovery.OperationResumable},
	}
	app.mu.Lock()
	app.applyReceiveStopLocked(engine.ReceiveStopEvidence{Source: engine.ReceiveShareStopRelays, Scope: narrow}, nil)
	app.mu.Unlock()
	app.work.Wait()
	kept, removed := decisions[diagnostics.EncodeIdentity(paused[:])], decisions[diagnostics.EncodeIdentity(historical[:])]
	if len(decisions) != 2 || kept["action"] != "retain" || kept["relay_coverage"] != "incomplete" ||
		removed["action"] != "retire" || removed["relay_coverage"] != "complete" || removed["share_stop"] != "relay_set" {
		t.Fatalf("stop decisions = %v", decisions)
	}
	if settled["operation"] != removed["operation"] || settled["share_instance_id"] != diagnostics.EncodeIdentity(instance[:]) ||
		settled["cleanup_result"] != "pending" {
		t.Fatalf("discard outcome = %v", settled)
	}
	raw, err := json.Marshal([]any{decisions, settled})
	scope, _ := narrow.MarshalText()
	if err != nil || strings.Contains(string(raw), "private-path") || strings.Contains(string(raw), strings.Split(string(scope), ".")[0]) {
		t.Fatal("checkpoint log exposed a raw error or recovery fingerprint")
	}
}

func TestPendingRelayStopsCannotCombineAcrossLinks(t *testing.T) {
	a, ab := stopScopeLinks(t)
	b := ab
	b.Relays = ab.Relays[1:]
	instance := catalog.ShareInstance{3}
	var discards atomic.Int32
	app := newApplication("scope", dependencies{
		log:   func(string, any) {},
		close: func(context.Context) error { return nil },
		discardReceive: func(_ context.Context, _ string, id receivecontract.OperationID, _ receivecontract.DiscardPolicy) (recovery.DiscardReport, error) {
			discards.Add(1)
			return recovery.DiscardReport{ID: id, Status: recovery.Discarded}, nil
		},
	})
	t.Cleanup(func() { _ = app.close() })
	tr := &receiveTransferRecord{id: "paused", shareInstance: instance, admitting: true, receiveOpID: receivecontract.OperationID{1},
		state: ReceiveTransferPaused, retention: engine.ReceiveRetentionCheckpoints, canRetry: true}
	app.receives[tr.id] = tr
	observe := func(capability link.Link) {
		app.applyReceiveStopLocked(engine.ReceiveStopEvidence{Source: engine.ReceiveShareStopRelays, Instance: instance, Scope: receivecontract.NewRecoveryScope(capability)}, nil)
	}
	app.mu.Lock()
	observe(a)
	observe(b)
	tr.admitting = false
	tr.originalScope = receivecontract.NewRecoveryScope(ab)
	app.settlePendingStopsLocked(tr)
	app.mu.Unlock()
	app.work.Wait()
	if discards.Load() != 0 || !tr.canRetry || !tr.retention.HasRetainedOutput() {
		t.Fatal("two unrelated attempts were combined")
	}
	app.mu.Lock()
	observe(ab)
	app.mu.Unlock()
	app.work.Wait()
	if discards.Load() != 1 || tr.retention.HasRetainedOutput() || tr.canRetry || app.isShareInstanceStoppedLocked(instance) {
		t.Fatal("a full round must retire the covered checkpoint without blocking other links")
	}
}

func TestPausedCheckpointUsesCurrentLinkOnlyForReattachment(t *testing.T) {
	a, ab := stopScopeLinks(t)
	instance := catalog.ShareInstance{1}
	original := receivecontract.NewRecoveryScope(ab)
	stop := engine.ReceiveStopEvidence{Source: engine.ReceiveShareStopRelays, Instance: instance, Scope: receivecontract.NewRecoveryScope(a)}
	app := newApplication("scope", dependencies{log: func(string, any) {}, close: func(context.Context) error { return nil }})
	t.Cleanup(func() { _ = app.close() })
	paused := func(id string, current link.Link) *receiveTransferRecord {
		tr := &receiveTransferRecord{id: id, sessionID: "narrow", capability: current, shareInstance: instance, originalScope: original,
			state: ReceiveTransferPaused, retention: engine.ReceiveRetentionCheckpoints, canRetry: true, receiveProgress: receiveProgress{restartReusableBytes: 512}}
		app.receives[id] = tr
		return tr
	}
	viaA := paused("via-a", a)
	viaAB := paused("via-ab", ab)
	app.mu.Lock()
	app.applyReceiveStopLocked(stop, nil)
	app.mu.Unlock()
	if projectReceiveView(viaA).CanResume || !projectReceiveView(viaAB).CanResume {
		t.Fatal("only the narrow link should require reopening")
	}
	app.mu.Lock()
	app.receiveStage = &receiveSessionRecord{id: "new", capability: ab, shareInstance: instance, hasCapability: true, state: ReceiveSessionConnected}
	app.requireReopenedLinkLocked(viaA)
	app.mu.Unlock()
	if !viaA.canRetry || viaA.sessionID != "new" || !viaA.originalScope.Covers(original) || viaA.restartReusableBytes != 512 {
		t.Fatal("newly joined link must remain usable if the old writer settles late")
	}
}
