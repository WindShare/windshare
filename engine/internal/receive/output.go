package receive

import (
	"context"
	"slices"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/link"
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

func (r *preparedRequest) relayStopScope(deps *Dependencies, scope receivecontract.RecoveryScope) receivecontract.RecoveryScope {
	if r.session == nil {
		return deps.relayStopScope(r.link, scope)
	}
	// An attached writer can see the terminal error just before the session
	// publishes it. Either way, the session owns the resolution for this race.
	if stop := r.session.Snapshot().Stop; stop.Source == ShareStopRelays {
		return stop.Scope
	}
	return r.session.deps.relayStopScope(r.session.request.Capability, scope)
}

// Discovery is cumulative and local. Once every route has reported a stop,
// all late bindings are frozen, even if the directory has since changed.
func (d *Dependencies) relayStopScope(capability link.Link, scope receivecontract.RecoveryScope) receivecontract.RecoveryScope {
	endpoints := d.ResolvedRelays
	if d.Discovery != nil {
		additional, pending := d.Discovery()
		if pending != nil {
			return receivecontract.RecoveryScope{}
		}
		endpoints = slices.Concat(endpoints, additional)
	}
	var aliases []string
	if d.RelayAliases != nil {
		aliases = d.RelayAliases(endpoints)
	}
	if len(capability.NodeAliases) == 0 && len(aliases) == 0 {
		return scope
	}
	return scope.WithConfirmedRelays(capability, endpoints, aliases)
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

// A standalone receive owns stop handling for its destination. A session host
// coordinates its own inventory across attached downloads and their writers.
func (s *operationSettlement) discardStoppedCheckpoints(authority output.Authority, stop StopEvidence, control task.Control) {
	ctx, cancel := control.CleanupContext()
	defer cancel()
	match := func(c transfer.Checkpoint) bool {
		if c.Operation.IsZero() || c.Operation == s.operation {
			return false
		}
		assessment := stop.Assess(c.Instance, c.Scope)
		if !assessment.Covered() && stop.Related(c.Instance, c.Scope) {
			assessment.traceDecision(control, c.Operation, c.Instance, "retain", assessment.Reason())
		}
		return assessment.Covered()
	}
	var busy, unverified, failures uint64
	report := func(r transfer.CheckpointDiscard) {
		assessment := stop.Assess(r.Instance, r.Scope)
		if r.Err != nil {
			failures++
		}
		if r.Operation.IsZero() || r.Operation == s.operation || !assessment.Covered() {
			s.recordOutputCleanup(output.ErrContract)
			return
		}
		var outcome string
		switch r.Disposition {
		case transfer.CheckpointRemoved:
			outcome = "removed"
			s.removedCheckpoints++
			if r.Err != nil {
				s.recordRuntimeCleanup(r.Err)
			}
		case transfer.CheckpointBusy, transfer.CheckpointUnverified:
			reason := "unverified"
			if r.Disposition == transfer.CheckpointBusy {
				busy++
				reason = "busy"
			} else {
				unverified++
			}
			assessment.traceDecision(control, r.Operation, r.Instance, "retain", reason)
			if r.Err != nil {
				s.recordOutputCleanup(r.Err)
			}
			return
		case transfer.CheckpointCleanupPending, transfer.CheckpointFailed:
			outcome = "failed"
			if r.Disposition == transfer.CheckpointCleanupPending {
				outcome = "pending"
			}
			if r.Err == nil {
				r.Err = output.ErrContract
			}
			s.recordOutputCleanup(r.Err)
		default:
			s.recordOutputCleanup(output.ErrContract)
			return
		}
		assessment.traceDecision(control, r.Operation, r.Instance, "retire", assessment.Reason())
		control.Diagnostics.Emit(diagnostics.New("receive.uncontinuable_output_retired", diagnostics.Fields{
			"operation":         diagnostics.Identity(r.Operation.Bytes()),
			"share_instance_id": diagnostics.Identity(r.Instance.Bytes()),
			"share_stop":        diagnostics.Text(stop.Source.String()),
			"cleanup_result":    diagnostics.Text(outcome),
			"failed":            diagnostics.Bool(r.Err != nil),
		}))
	}
	err := authority.DiscardMatching(ctx, match, report)
	if err != nil {
		s.recordOutputCleanup(err)
	}
	control.Diagnostics.Emit(diagnostics.New("receive.stopped_output_lookup", diagnostics.Fields{
		"share_stop":  diagnostics.Text(stop.Source.String()),
		"removed":     diagnostics.Uint(s.removedCheckpoints),
		"busy":        diagnostics.Uint(busy),
		"unverified":  diagnostics.Uint(unverified),
		"task_errors": diagnostics.Uint(failures),
		"scan_failed": diagnostics.Bool(err != nil),
	}))
}
