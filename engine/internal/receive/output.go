package receive

import (
	"context"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/engine/internal/task"
	"github.com/windshare/windshare/engine/output"
)

var errGetOutputAdapterContract = output.ErrContract

type OutputLookupKind = output.LookupKind
type OutputOperation = output.Operation
type OutputReservation = output.Reservation
type OutputLookup = output.Lookup
type OutputAuthority = output.Authority
type OutputConfig = output.Config
type OutputFactoryFunc = output.FactoryFunc
type OutputFactory = output.Factory
type NameAdjustment = output.NameAdjustment
type NameAdjustmentSummary = output.NameAdjustmentSummary

const MaxNameAdjustmentSamples = output.MaxNameAdjustmentSamples

const (
	OutputLookupCreateReady    = output.OutputLookupCreateReady
	OutputLookupNotFound       = output.OutputLookupNotFound
	OutputLookupReopened       = output.OutputLookupReopened
	OutputLookupAlreadyRunning = output.OutputLookupAlreadyRunning
	OutputLookupNeedsAttention = output.OutputLookupNeedsAttention
	OutputLookupAmbiguous      = output.OutputLookupAmbiguous
)

type getOutputLookupKind = OutputLookupKind
type getOutputOperation = OutputOperation
type getOutputLookup = OutputLookup
type getOutputAuthority = OutputAuthority
type getOutputAuthorityConfig = OutputConfig
type getOutputAuthorityFactory = OutputFactory

const (
	getOutputLookupCreateReady    = OutputLookupCreateReady
	getOutputLookupNotFound       = OutputLookupNotFound
	getOutputLookupReopened       = OutputLookupReopened
	getOutputLookupAlreadyRunning = OutputLookupAlreadyRunning
	getOutputLookupNeedsAttention = OutputLookupNeedsAttention
	getOutputLookupAmbiguous      = OutputLookupAmbiguous
)

type getOperationMaterializer struct{ operation OutputOperation }

func (m getOperationMaterializer) OpenDirectTree(ctx context.Context, intent transfer.ReceiveIntent) (transfer.DirectTreeSession, error) {
	if !m.operation.Valid() || intent.IsZero() || !intent.Equal(m.operation.Intent) {
		return nil, transfer.ErrInvalidOutputBinding
	}
	return m.operation.Materializer.OpenDirectTree(ctx, intent)
}

// StopEvidence belongs to one attempt. Relay observations from different links
// or rounds must never be combined to authorize checkpoint deletion.
type StopEvidence struct {
	Source   ShareStopSource
	Instance catalog.ShareInstance
	Scope    receivecontract.RecoveryScope
}

func (r *Result) StopEvidence() StopEvidence {
	return StopEvidence{Source: r.Recovery.ShareStop, Instance: r.ShareInstance, Scope: r.LinkScope}
}

// StopAssessment describes the evidence for one checkpoint, independently of
// whether local output is safe to remove. It never contains capability material.
type StopAssessment struct {
	Source ShareStopSource
	match  stopMatch
}

type stopMatch string

const (
	unconfirmedStop      stopMatch = "unconfirmed"
	differentInstance    stopMatch = "instance_mismatch"
	differentShare       stopMatch = "share_mismatch"
	missingOriginalScope stopMatch = "original_scope_missing"
	missingLinkScope     stopMatch = "link_scope_missing"
	authenticatedSender  stopMatch = "authenticated_sender"
	completeRelays       stopMatch = "original_relays_covered"
	incompleteRelays     stopMatch = "original_relays_not_covered"
)

func (a StopAssessment) Reason() string { return string(a.match) }

func (a StopAssessment) Covered() bool {
	return a.match == authenticatedSender || a.match == completeRelays
}

func (a StopAssessment) RelayCoverage() string {
	switch {
	case a.Source != ShareStopRelays:
		return "not_applicable"
	case a.match == completeRelays:
		return "complete"
	case a.match == incompleteRelays:
		return "incomplete"
	default:
		return "unknown"
	}
}

// Only an authenticated sender can retire a known instance without its original routes.
func (stop StopEvidence) Assess(instance catalog.ShareInstance, original receivecontract.RecoveryScope) StopAssessment {
	joined := !stop.Instance.IsZero() && !instance.IsZero()
	scoped := !stop.Scope.IsZero() && !original.IsZero()
	switch {
	case stop.Source != ShareStopSender && stop.Source != ShareStopRelays:
		return StopAssessment{stop.Source, unconfirmedStop}
	case joined && stop.Instance != instance:
		return StopAssessment{stop.Source, differentInstance}
	case scoped && !stop.Scope.SameShare(original):
		return StopAssessment{stop.Source, differentShare}
	case stop.Source == ShareStopSender && (joined || scoped):
		return StopAssessment{stop.Source, authenticatedSender}
	case original.IsZero():
		return StopAssessment{stop.Source, missingOriginalScope}
	case stop.Scope.IsZero():
		return StopAssessment{stop.Source, missingLinkScope}
	case !stop.Scope.Covers(original):
		return StopAssessment{stop.Source, incompleteRelays}
	default:
		return StopAssessment{stop.Source, completeRelays}
	}
}

// Related limits diagnostics to plausible matches during inventory scans.
// A matching instance alone cannot authorize cleanup after a scope conflict.
func (stop StopEvidence) Related(instance catalog.ShareInstance, original receivecontract.RecoveryScope) bool {
	if !stop.Instance.IsZero() && !instance.IsZero() {
		return stop.Instance == instance
	}
	return stop.Scope.SameShare(original)
}

func (stop StopEvidence) Covers(instance catalog.ShareInstance, original receivecontract.RecoveryScope) bool {
	return stop.Assess(instance, original).Covered()
}

func (a StopAssessment) traceDecision(control task.Control, id receivecontract.OperationID, instance catalog.ShareInstance, action, reason string) {
	if !control.Diagnostics.Enabled() || a.Source == ShareStopUnconfirmed {
		return
	}
	control.Diagnostics.Emit(diagnostics.New("receive.stopped_output_decision", diagnostics.Fields{
		"operation":         diagnostics.Identity(id.Bytes()),
		"share_instance_id": diagnostics.Identity(instance.Bytes()),
		"share_stop":        diagnostics.Text(a.Source.String()),
		"relay_coverage":    diagnostics.Text(a.RelayCoverage()),
		"action":            diagnostics.Text(action),
		"reason":            diagnostics.Text(reason),
	}))
}

// A confirmed stop can precede descriptor admission. Only reacquire the
// task this request could have resumed. Normal joins never pay for this scan.
func (p *getOutputPreparation) reopenStopped(input preparedRequest, result Result, control task.Control) error {
	recovery := result.Recovery
	if !recovery.ShareStopped() || recovery.NeedsInspection() || input.admission == OutputRedownload ||
		p.authority == nil || p.scope.IsZero() {
		return nil
	}
	selector := receivecontract.AutomaticOperation()
	if !input.operationID.IsZero() {
		selector, _ = receivecontract.SelectOperationID(input.operationID)
	}
	stop := result.StopEvidence()
	match := func(intent transfer.ReceiveIntent, saved receivecontract.RecoveryScope) bool {
		if !input.operationID.IsZero() && intent.OperationID() != input.operationID {
			return false
		}
		if !intent.SelectionRules().Equal(input.selection) {
			return false
		}
		instance := intent.ShareInstance()
		assessment := stop.Assess(instance, saved)
		// Automatic lookup also visits unrelated tasks. A rejected match is
		// otherwise indistinguishable from an empty destination.
		if !assessment.Covered() && (!input.operationID.IsZero() || stop.Related(instance, saved)) {
			assessment.traceDecision(control, intent.OperationID(), instance, "retain", assessment.Reason())
		}
		return assessment.Covered()
	}
	ctx, cancel := control.CleanupContext()
	defer cancel()
	lookup, err := p.authority.ReopenMatching(ctx, selector, match)
	if err == nil && (!lookup.Valid() || lookup.Kind == output.OutputLookupCreateReady) {
		err = output.ErrContract
	}
	if err == nil && lookup.Kind == output.OutputLookupReopened {
		op := lookup.Operation
		if op.Control == nil || !match(op.Intent, op.RecoveryScope) {
			err = output.ErrContract
		} else {
			p.operation = &op
		}
	}
	fields := diagnostics.Fields{
		"share_stop": diagnostics.Text(recovery.ShareStop.String()),
		"lookup":     diagnostics.Text(stoppedLookupStatus(lookup.Kind, err)),
	}
	if !input.operationID.IsZero() {
		fields["requested_operation"] = diagnostics.Identity(input.operationID.Bytes())
	}
	if lookup.Kind == OutputLookupReopened && err == nil {
		fields["operation"] = diagnostics.Identity(lookup.Operation.Intent.OperationID().Bytes())
		fields["share_instance_id"] = diagnostics.Identity(lookup.Operation.Intent.ShareInstance().Bytes())
	} else if !lookup.BlockingOperation.IsZero() {
		fields["blocking_operation"] = diagnostics.Identity(lookup.BlockingOperation.Bytes())
	}
	control.Diagnostics.Emit(diagnostics.New("receive.stopped_output_lookup", fields))
	return err
}

func stoppedLookupStatus(kind OutputLookupKind, err error) string {
	if err != nil {
		return "failed"
	}
	switch kind {
	case OutputLookupReopened:
		return "reopened"
	case OutputLookupAlreadyRunning:
		return "busy"
	case OutputLookupNeedsAttention:
		return "needs_attention"
	case OutputLookupAmbiguous:
		return "ambiguous"
	default:
		return "no_match"
	}
}
