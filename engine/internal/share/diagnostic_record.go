package share

import (
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/session/protocolsession"
	"github.com/windshare/windshare/engine/internal/task"
)

func (o *observations) stopped(result task.Settlement, shutdown shutdownResult) {
	if !o.detailed {
		return
	}
	record := Observation{Milestone: ShareStopped, Failure: result.CleanupError}.DiagnosticRecord()
	fields := diagnostics.Fields{
		"outcome":                 diagnostics.Text(result.Outcome.String()),
		"failure_class":           diagnostics.Text(result.FailureClass.String()),
		"cleanup_class":           diagnostics.Text(result.CleanupClass.String()),
		"cleanup_route_stop_only": diagnostics.Bool(shutdown.onlyRouteStopsFailed()),
	}
	if result.Err != nil {
		fields["operation_failure"] = diagnostics.Text(result.Err.Error())
	}
	o.control.Diagnostics.Emit(record.With(fields))
}

func (value Observation) DiagnosticRecord() diagnostics.Record {
	fields := diagnostics.Fields{"stage": diagnostics.Text(string(value.Milestone))}
	if value.Failure != nil {
		fields["failure"] = diagnostics.Text(value.Failure.Error())
	}
	correlation := diagnostics.Fields{}
	if !value.ShareInstance.IsZero() {
		correlation["share_instance_id"] = diagnostics.Identity(value.ShareInstance[:])
	}
	if value.Session != (protocolsession.ProtocolSessionID{}) {
		correlation["protocol_session_id"] = diagnostics.Identity(value.Session[:])
	}
	return diagnostics.New("share_workflow", fields).Correlate(correlation)
}
