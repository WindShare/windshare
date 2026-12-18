package receive

import (
	"context"
	"errors"
	"testing"

	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/session"
	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/core/transfer/receivecontract"
)

type savedOutputAuthority struct {
	*retainedAttemptAuthority
	saved []transfer.CheckpointDiscard
	err   error
	scans int
}

func (a *savedOutputAuthority) DiscardMatching(_ context.Context, match transfer.RecoveryMatch, report func(transfer.CheckpointDiscard)) error {
	a.scans++
	for _, r := range a.saved {
		if match(r.Checkpoint) {
			report(r)
		}
	}
	return a.err
}

func TestStopEvidenceGovernsSavedOperationSettlement(t *testing.T) {
	original := validSessionCapability(t)
	original.Relays = append(original.Relays, "https://b.example")
	narrowed := original
	narrowed.Relays = original.Relays[:1]
	senderStop := peerSessionTerminalError(t, session.SessionStoppedCode)
	relayStop := relayset.ErrReceiverShareStopped
	lookupErr := errors.New("cannot read destination")
	closeErr := errors.New("destination close failed")
	for _, test := range []struct {
		name             string
		stop             error
		instance         catalog.ShareInstance
		bound            bool
		missingScope     bool
		lookupErr        error
		closeErr         error
		want             ProgressRetention
		removed          uint64
		reason, coverage string
	}{
		{name: "sender stop covers all routes", stop: senderStop, want: RetentionNone, removed: 1, reason: "authenticated_sender", coverage: "not_applicable"},
		{name: "pre-join removal survives destination close failure", stop: senderStop, closeErr: closeErr, want: RetentionNone, removed: 1, reason: "authenticated_sender", coverage: "not_applicable"},
		{name: "other instance", stop: senderStop, instance: catalog.ShareInstance{99}, want: RetentionNone},
		{name: "unowned reduced relay set", stop: relayStop, want: RetentionNone, reason: "original_relays_not_covered", coverage: "incomplete"},
		{name: "reopened through fewer routes", stop: relayStop, bound: true, want: RetentionCheckpoints, reason: "original_relays_not_covered", coverage: "incomplete"},
		{name: "missing saved scope", stop: relayStop, bound: true, missingScope: true, want: RetentionCheckpoints, reason: "original_scope_missing", coverage: "unknown"},
		{name: "lookup failure preserves stop", stop: relayStop, lookupErr: lookupErr, want: RetentionNone},
	} {
		t.Run(test.name, func(t *testing.T) {
			prepared, owner := recoveryTestPreparation(t)
			owner.closeErr = test.closeErr
			prepared.operation.RecoveryScope = receivecontract.NewRecoveryScope(original)
			prepared.scope = receivecontract.NewRecoveryScope(narrowed)
			if test.missingScope {
				prepared.scope = prepared.operation.RecoveryScope
				prepared.operation.RecoveryScope = receivecontract.RecoveryScope{}
			}
			intent := prepared.operation.Intent
			if !test.bound {
				saved := transfer.Checkpoint{Operation: intent.OperationID(), Instance: intent.ShareInstance(), Scope: prepared.operation.RecoveryScope}
				inventory := &savedOutputAuthority{retainedAttemptAuthority: owner, err: test.lookupErr}
				if test.lookupErr == nil {
					inventory.saved = []transfer.CheckpointDiscard{{Checkpoint: saved, Disposition: transfer.CheckpointRemoved}}
				}
				prepared.authority = inventory
				prepared.operation = nil
			}
			stream, err := diagnostics.NewStream(16, nil)
			if err != nil {
				t.Fatal(err)
			}
			request := Request{Capability: narrowed, Connectivity: ConnectivityRelayOnly, Diagnostics: stream.Sink()}
			completed := runOperation(t.Context(), request, Dependencies{}, func(_ context.Context, _ preparedRequest, _ Dependencies, retained *getOutputPreparation) attemptOutcome {
				*retained = prepared
				return preparationAttemptOutcome(preparationOutcome{step: stepNetworkFailure, failure: Failure{Cause: test.stop}, shareInstance: test.instance})
			})
			stream.Close()
			var records []diagnostics.Record
			for record := range stream.Records() {
				records = append(records, record)
			}
			decision, found := findDiagnosticRecord(records, "receive.stopped_output_decision")
			fields := decision.Payload()
			if found != (test.reason != "") || fields.Get("reason").Text() != test.reason ||
				fields.Get("relay_coverage").Text() != test.coverage {
				t.Fatalf("unexpected decision: %+v", fields)
			}
			if found && (fields.Get("operation").Text() != diagnostics.EncodeIdentity(intent.OperationID().Bytes()) ||
				fields.Get("share_instance_id").Text() != diagnostics.EncodeIdentity(intent.ShareInstance().Bytes()) ||
				fields.Get("share_stop").Text() != completed.Value.Recovery.ShareStop.String()) {
				t.Fatalf("lost checkpoint identity or evidence: %+v", fields)
			}
			retirement, retired := findDiagnosticRecord(records, "receive.uncontinuable_output_retired")
			if retired != (test.removed > 0) || (retired && (retirement.Payload().Get("cleanup_result").Text() != "removed" ||
				retirement.Payload().Get("operation").Text() != fields.Get("operation").Text())) {
				t.Fatalf("cleanup does not match decision: %+v", retirement)
			}
			stop := completed.Value.StopEvidence()
			if !stop.Scope.Covers(prepared.scope) || !prepared.scope.Covers(stop.Scope) {
				t.Fatal("settlement lost the current link scope")
			}
			if test.bound && !test.missingScope && !completed.Value.OriginalScope.Covers(receivecontract.NewRecoveryScope(original)) {
				t.Fatal("resume replaced the original scope")
			}
			recovery := completed.Value.Recovery
			wantErr := test.lookupErr
			if test.closeErr != nil {
				wantErr = test.closeErr
			}
			if !test.bound && !completed.Value.Operation.IsZero() {
				t.Fatal("inventory adopted a saved task as the current operation")
			}
			if completed.Value.StoppedCheckpointsRemoved != test.removed || !recovery.ShareStopped() || recovery.Retention != test.want || recovery.NeedsInspection() != (test.lookupErr != nil) ||
				!errors.Is(completed.CleanupError, wantErr) || owner.discards != 0 || owner.closes != 1 {
				t.Fatalf("recovery=%+v cleanup=%v discards=%d closes=%d", recovery, completed.CleanupError, owner.discards, owner.closes)
			}
		})
	}
}

func TestStopSettlesCurrentAndSavedCheckpointsIndependently(t *testing.T) {
	capability := validSessionCapability(t)
	wide := capability
	wide.Relays = append(wide.Relays, "https://second.example")
	removeErr := errors.New("scratch removal failed")
	closeErr := errors.New("handle release failed")
	for _, tc := range []struct {
		name                   string
		cause                  error
		attached               bool
		siblingErr             error
		wantScans, wantCurrent int
		wantRemoved            uint64
	}{
		{name: "unconfirmed failure", cause: context.DeadlineExceeded},
		{name: "attached session owns inventory", cause: relayset.ErrReceiverShareStopped, attached: true},
		{name: "relay retains current but removes covered sibling", cause: relayset.ErrReceiverShareStopped, wantScans: 1, wantRemoved: 1},
		{name: "sender covers both and late close is runtime only", cause: peerSessionTerminalError(t, session.SessionStoppedCode), siblingErr: closeErr, wantScans: 1, wantCurrent: 1, wantRemoved: 2},
		{name: "one cleanup failure does not block another", cause: relayset.ErrReceiverShareStopped, siblingErr: removeErr, wantScans: 1, wantRemoved: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prepared, owner := recoveryTestPreparation(t)
			prepared.scope = receivecontract.NewRecoveryScope(capability)
			prepared.operation.RecoveryScope = receivecontract.NewRecoveryScope(wide)
			intent := prepared.operation.Intent
			saved := func(offset byte, status transfer.CheckpointDisposition, err error) transfer.CheckpointDiscard {
				id := intent.OperationID()
				id[len(id)-1] ^= offset
				c := transfer.Checkpoint{Operation: id, Instance: intent.ShareInstance(), Scope: prepared.scope}
				return transfer.CheckpointDiscard{Checkpoint: c, Disposition: status, Err: err}
			}
			inventory := &savedOutputAuthority{retainedAttemptAuthority: owner}
			prepared.authority = inventory
			// An inventory cannot authorize a second discard of the current ID.
			inventory.saved = []transfer.CheckpointDiscard{
				saved(0, transfer.CheckpointRemoved, nil),
				saved(1, transfer.CheckpointBusy, nil),
				saved(2, transfer.CheckpointUnverified, nil),
			}
			var lateErr error
			if tc.siblingErr == removeErr {
				inventory.saved = append(inventory.saved, saved(3, transfer.CheckpointCleanupPending, removeErr))
			} else {
				lateErr = tc.siblingErr
			}
			inventory.saved = append(inventory.saved, saved(4, transfer.CheckpointRemoved, lateErr))
			request := Request{Capability: capability, Connectivity: ConnectivityRelayOnly}
			if tc.attached {
				request.Session = &Session{}
			}
			completed := runOperation(t.Context(), request, Dependencies{}, func(_ context.Context, _ preparedRequest, _ Dependencies, retained *getOutputPreparation) attemptOutcome {
				*retained = prepared
				return preparationAttemptOutcome(preparationOutcome{step: stepNetworkFailure, failure: Failure{Cause: tc.cause}, shareInstance: intent.ShareInstance()})
			})
			result := completed.Value
			if inventory.scans != tc.wantScans || owner.discards != tc.wantCurrent || owner.closes != 1 ||
				result.Operation != intent.OperationID() || result.StoppedCheckpointsRemoved != tc.wantRemoved {
				t.Fatalf("scans=%d current=%d closes=%d removed=%d", inventory.scans, owner.discards, owner.closes, result.StoppedCheckpointsRemoved)
			}
			wantRetention := RetentionCheckpoints
			if tc.wantCurrent == 1 {
				wantRetention = RetentionDiscarded
			}
			if result.Recovery.Retention != wantRetention || !errors.Is(completed.CleanupError, tc.siblingErr) ||
				result.Recovery.NeedsInspection() != (tc.siblingErr == removeErr) || !completed.Settlement.Valid() {
				t.Fatalf("recovery=%+v cleanup=%v", result.Recovery, completed.CleanupError)
			}
		})
	}
}

func TestRelayStopUsesResolvedEndpointsForStandaloneAndAttachedDownloads(t *testing.T) {
	direct := validSessionCapability(t)
	alias := direct
	alias.Relays, alias.NodeAliases = nil, []string{"west"}
	original := receivecontract.NewRecoveryScope(direct)
	deps := Dependencies{Discovery: func() ([]string, *relayset.PendingDiscovery) {
		return direct.Relays, nil
	}}
	session, err := NewSession(SessionRequest{Capability: alias, Connectivity: ConnectivityRelayOnly}, deps)
	if err != nil {
		t.Fatal(err)
	}
	defer session.cancel()
	session.finishState(nil, relayset.ErrReceiverShareStopped, ShareStopRelays)
	if !session.Snapshot().Stop.Scope.Covers(original) {
		t.Fatal("session lost endpoint from late directory expansion")
	}
	for _, attached := range []bool{false, true} {
		prepared, owner := recoveryTestPreparation(t)
		prepared.scope = receivecontract.NewRecoveryScope(alias)
		prepared.operation.RecoveryScope = original
		request := Request{Capability: alias, Connectivity: ConnectivityRelayOnly}
		d := deps
		if attached {
			request.Session, d = session, Dependencies{}
		}
		completed := runOperation(t.Context(), request, d, func(_ context.Context, _ preparedRequest, _ Dependencies, retained *getOutputPreparation) attemptOutcome {
			*retained = prepared
			return preparationAttemptOutcome(preparationOutcome{step: stepNetworkFailure, failure: Failure{Cause: relayset.ErrReceiverShareStopped}})
		})
		if owner.discards != 1 || completed.Value.Recovery.Retention != RetentionDiscarded || !completed.Value.LinkScope.Covers(original) {
			t.Fatalf("attached=%t discarded=%d recovery=%+v", attached, owner.discards, completed.Value.Recovery)
		}
	}
}

func TestRelayStopResolvesOnlyVerifiedAliasesOfStoppedEndpoints(t *testing.T) {
	direct := validSessionCapability(t)
	alias := direct
	alias.Relays, alias.NodeAliases = nil, []string{"west"}
	original := receivecontract.NewRecoveryScope(alias)
	scope := receivecontract.NewRecoveryScope(direct)
	deps := Dependencies{ResolvedRelays: direct.Relays}
	if deps.relayStopScope(direct, scope).Covers(original) {
		t.Fatal("a URL alone cannot prove a saved alias")
	}
	deps.RelayAliases = func(endpoints []string) []string {
		if len(endpoints) != 1 || endpoints[0] != direct.Relays[0] {
			t.Fatal("unexpected endpoints for reverse lookup")
		}
		return alias.NodeAliases
	}
	expanded := deps.relayStopScope(direct, scope)
	if !expanded.Covers(original) {
		t.Fatal("verified reverse alias did not cover saved checkpoint")
	}
	deps.Discovery = func() ([]string, *relayset.PendingDiscovery) { return nil, &relayset.PendingDiscovery{} }
	if !deps.relayStopScope(direct, scope).IsZero() {
		t.Fatal("pending discovery must not authorize cleanup")
	}
}

func TestStopEvidenceRequiresIndependentIdentityAndCoverage(t *testing.T) {
	a := validSessionCapability(t)
	ab := a
	ab.Relays = append(ab.Relays, "https://b.example")
	other := a
	other.ReadSecret = make([]byte, len(a.ReadSecret))
	other.ReadSecret[0] = a.ReadSecret[0] ^ 1
	narrow, wide := receivecontract.NewRecoveryScope(a), receivecontract.NewRecoveryScope(ab)
	instance := catalog.ShareInstance{1}
	relay := StopEvidence{Source: ShareStopRelays, Instance: instance, Scope: wide}
	sender := StopEvidence{Source: ShareStopSender, Instance: instance, Scope: narrow}
	initial := StopEvidence{Source: ShareStopRelays, Scope: wide}
	unknown := receivecontract.RecoveryScope{}
	for _, tc := range []struct {
		name     string
		stop     StopEvidence
		original receivecontract.RecoveryScope
		want     bool
	}{
		{"no evidence", StopEvidence{}, narrow, false},
		{"wider link", relay, narrow, true},
		{"same link", relay, wide, true},
		{"unknown routes", relay, unknown, false},
		{"sender covers other routes", sender, wide, true},
		{"sender recognizes authenticated instance", sender, unknown, true},
		{"conflicting capability", sender, receivecontract.NewRecoveryScope(other), false},
		{"initial stop verified by scope", initial, narrow, true},
		{"initial stop missing scope", initial, unknown, false},
	} {
		if tc.stop.Covers(instance, tc.original) != tc.want {
			t.Errorf("%s: want covers=%t", tc.name, tc.want)
		}
	}
	if relay.Covers(catalog.ShareInstance{2}, wide) || sender.Covers(catalog.ShareInstance{2}, narrow) {
		t.Fatal("capability overrode a conflicting content instance")
	}
}
