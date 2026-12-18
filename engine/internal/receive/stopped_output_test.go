package receive

import (
	"context"
	"errors"
	"testing"

	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/session"
	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/core/transfer/receivecontract"
)

type savedOutputAuthority struct {
	*retainedAttemptAuthority
	saved OutputOperation
	err   error
}

func (a *savedOutputAuthority) ReopenMatching(_ context.Context, _ receivecontract.OperationSelection, match transfer.RecoveryMatch) (OutputLookup, error) {
	if a.err != nil {
		return OutputLookup{}, a.err
	}
	if !match(a.saved.Intent, a.saved.RecoveryScope) {
		return OutputLookup{Kind: OutputLookupNotFound}, nil
	}
	return OutputLookup{Kind: OutputLookupReopened, Operation: a.saved}, nil
}

func TestStopEvidenceGovernsSavedOperationSettlement(t *testing.T) {
	original := validSessionCapability(t)
	original.Relays = append(original.Relays, "https://b.example")
	narrowed := original
	narrowed.Relays = original.Relays[:1]
	senderStop := peerSessionTerminalError(t, session.SessionStoppedCode)
	relayStop := relayset.ErrReceiverShareStopped
	lookupErr := errors.New("cannot read destination")
	for _, test := range []struct {
		name         string
		stop         error
		instance     catalog.ShareInstance
		bound        bool
		missingScope bool
		lookupErr    error
		want         ProgressRetention
	}{
		{name: "sender stop covers all routes", stop: senderStop, want: RetentionDiscarded},
		{name: "other instance", stop: senderStop, instance: catalog.ShareInstance{99}, want: RetentionNone},
		{name: "unowned reduced relay set", stop: relayStop, want: RetentionNone},
		{name: "reopened through fewer routes", stop: relayStop, bound: true, want: RetentionCheckpoints},
		{name: "missing saved scope", stop: relayStop, bound: true, missingScope: true, want: RetentionCheckpoints},
		{name: "lookup failure preserves stop", stop: relayStop, lookupErr: lookupErr, want: RetentionNone},
	} {
		t.Run(test.name, func(t *testing.T) {
			prepared, owner := recoveryTestPreparation(t)
			prepared.operation.RecoveryScope = receivecontract.NewRecoveryScope(original)
			prepared.scope = receivecontract.NewRecoveryScope(narrowed)
			if test.missingScope {
				prepared.scope = prepared.operation.RecoveryScope
				prepared.operation.RecoveryScope = receivecontract.RecoveryScope{}
			}
			if !test.bound {
				prepared.authority = &savedOutputAuthority{owner, *prepared.operation, test.lookupErr}
				prepared.operation = nil
			}
			request := Request{Capability: narrowed, Connectivity: ConnectivityRelayOnly}
			completed := runOperation(t.Context(), request, Dependencies{}, func(_ context.Context, _ preparedRequest, _ Dependencies, retained *getOutputPreparation) attemptOutcome {
				*retained = prepared
				return preparationAttemptOutcome(preparationOutcome{step: stepNetworkFailure, failure: Failure{Cause: test.stop}, shareInstance: test.instance})
			})
			stop := completed.Value.StopEvidence()
			if !stop.Scope.Covers(prepared.scope) || !prepared.scope.Covers(stop.Scope) {
				t.Fatal("settlement lost the current link scope")
			}
			if test.bound && !test.missingScope && !completed.Value.OriginalScope.Covers(receivecontract.NewRecoveryScope(original)) {
				t.Fatal("resume replaced the original scope")
			}
			recovery := completed.Value.Recovery
			if !recovery.ShareStopped() || recovery.Retention != test.want || recovery.NeedsInspection() != (test.lookupErr != nil) ||
				!errors.Is(completed.CleanupError, test.lookupErr) || (owner.discards == 1) != (test.want == RetentionDiscarded) || owner.closes != 1 {
				t.Fatalf("recovery=%+v cleanup=%v discards=%d closes=%d", recovery, completed.CleanupError, owner.discards, owner.closes)
			}
		})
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
