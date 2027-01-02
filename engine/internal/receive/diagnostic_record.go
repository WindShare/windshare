package receive

import (
	"slices"
	"strconv"

	"github.com/windshare/windshare/connectivity/v2peer"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/engine/internal/task"
)

func (state *operationSettlement) traceRecovery(sink diagnostics.Sink, completed task.Completion[Result], attempt uint64, idle bool, actions []RecoveryAction) {
	if !sink.Enabled() {
		return
	}
	recovery := completed.Value.Recovery
	sink.Emit(diagnostics.New("receive.output_recovery_evaluated", diagnostics.Fields{
		"operation":           diagnostics.Identity(completed.Value.Operation.Bytes()),
		"share_instance_id":   diagnostics.Identity(state.shareInstance.Bytes()),
		"attempt":             diagnostics.Uint(attempt),
		"outcome":             diagnostics.Text(completed.Outcome.String()),
		"failure_class":       diagnostics.Text(completed.FailureClass.String()),
		"reason":              diagnostics.Text(recovery.Reason.String()),
		"retention":           diagnostics.Text(recovery.Retention.String()),
		"cleanup_scope":       diagnostics.Text(completed.Value.CleanupScope.String()),
		"share_stop":          diagnostics.Text(recovery.ShareStop.String()),
		"source_drift":        diagnostics.Text(recovery.SourceDrift.String()),
		"inspection_required": diagnostics.Bool(recovery.NeedsInspection()),
		"cleanup_pending":     diagnostics.Bool(recovery.CleanupPending()),
		"needs_new_link":      diagnostics.Bool(recovery.NeedsNewLink()),
		"output_idle":         diagnostics.Bool(idle),
		"retry_allowed":       diagnostics.Bool(slices.Contains(actions, RecoveryRetry)),
	}))
}

func (v GenerationChanged) DiagnosticRecord() diagnostics.Record {
	return diagnostics.New("receive_generation_changed", diagnostics.Fields{
		"previous_protocol_session_id": diagnostics.Identity(v.Previous[:]),
	}).Correlate(diagnostics.Fields{"protocol_session_id": diagnostics.Identity(v.Current[:]), "receive_operation_id": diagnostics.Identity(v.Operation[:]), "transfer_job_id": diagnostics.Identity(v.Job[:])})
}
func (v AdmissionObserved) DiagnosticRecord() diagnostics.Record {
	f := diagnostics.Fields{"trigger": diagnostics.Text(string(v.Trigger)), "terminal_owner": diagnostics.Text(string(v.TerminalOwner))}
	if v.Cause != nil {
		f["cause"] = diagnostics.Text(v.Cause.Error())
	}
	return diagnostics.New("receive_admission_decision", f).Correlate(diagnostics.Fields{"protocol_session_id": diagnostics.Identity(v.Session[:]), "receive_operation_id": diagnostics.Identity(v.Operation[:]), "transfer_job_id": diagnostics.Identity(v.Job[:])})
}
func (v RelayContentClaimed) DiagnosticRecord() diagnostics.Record {
	return diagnostics.New("receive_relay_content_claimed", diagnostics.Fields{"trigger": diagnostics.Text(string(v.Trigger))}).Correlate(diagnostics.Fields{"protocol_session_id": diagnostics.Identity(v.Session[:]), "receive_operation_id": diagnostics.Identity(v.Operation[:]), "transfer_job_id": diagnostics.Identity(v.Job[:])})
}
func (o getObservation) peerTerminated(v v2peer.ReceiverTerminationTrace, reason ReceiverLocalStopReason) {
	if o.control.Diagnostics.Enabled() {
		record := v.DiagnosticRecord().With(diagnostics.Fields{"local_stop_reason": diagnostics.Text(reason.DiagnosticName())})
		record = record.Correlate(diagnostics.Fields{"protocol_session_id": diagnostics.Identity(o.session[:])})
		o.control.Diagnostics.Emit(record)
	}
}
func (v ReceiverLocalStopReason) DiagnosticName() string {
	switch v {
	case ReceiverLocalStopNone:
		return "none"
	case ReceiverLocalStopCaller:
		return "caller"
	case ReceiverLocalStopOutputAdmission:
		return "output_admission"
	case ReceiverLocalStopRuntimeSessionFailure:
		return "runtime_session_failure"
	case ReceiverLocalStopNormalCompletion:
		return "normal_completion"
	default:
		return "unknown_" + strconv.FormatUint(uint64(v), 10)
	}
}
