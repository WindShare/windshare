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

// Covers requires a verified share identity even before descriptor admission.
// Only an authenticated sender can retire a known instance without its original routes.
func (stop StopEvidence) Covers(instance catalog.ShareInstance, original receivecontract.RecoveryScope) bool {
	joined := !stop.Instance.IsZero() && !instance.IsZero()
	if joined && stop.Instance != instance {
		return false
	}
	switch stop.Source {
	case ShareStopSender:
		if stop.Scope.IsZero() || original.IsZero() {
			return joined
		}
		return stop.Scope.SameShare(original)
	case ShareStopRelays:
		return stop.Scope.Covers(original)
	default:
		return false
	}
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
		return intent.SelectionRules().Equal(input.selection) && stop.Covers(intent.ShareInstance(), saved)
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
	control.Diagnostics.Emit(diagnostics.New("receive.stopped_output_lookup", diagnostics.Fields{
		"requested_operation": diagnostics.Identity(input.operationID.Bytes()),
		"operation":           diagnostics.Identity(lookup.Operation.Intent.OperationID().Bytes()),
		"share_instance_id":   diagnostics.Identity(lookup.Operation.Intent.ShareInstance().Bytes()),
		"share_stop":          diagnostics.Text(recovery.ShareStop.String()),
		"lookup":              diagnostics.Uint(uint64(lookup.Kind)),
		"failed":              diagnostics.Bool(err != nil),
	}))
	return err
}
