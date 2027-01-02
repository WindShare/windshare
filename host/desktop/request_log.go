package desktop

import (
	"net/url"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/core/urlhost"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/account"
	"github.com/windshare/windshare/engine/recovery"
	"github.com/windshare/windshare/host/desktop/internal/pickup"
)

type requestResultLog struct {
	Generation        uint64 `json:"generation,omitempty"`
	RequestID         string `json:"request_id"`
	Command           string `json:"command"`
	Action            string `json:"action,omitempty"`
	OperationID       string `json:"operation_id,omitempty"`
	SourceOperationID string `json:"source_operation_id,omitempty"`
	TaskID            string `json:"task_id,omitempty"`
	SetupID           string `json:"setup_id,omitempty"`
	SessionID         string `json:"session_id,omitempty"`
	SelectionMode     string `json:"selection_mode,omitempty"`
	PathCount         int    `json:"path_count,omitempty"`
	NodeOverrideCount int    `json:"node_override_count,omitempty"`
	RelayOrigin       string `json:"relay_origin,omitempty"`
	FrontendOrigin    string `json:"frontend_origin,omitempty"`
	Accepted          bool   `json:"accepted"`
	ErrorCode         string `json:"error_code,omitempty"`
}

// Request acceptance is distinct from the eventual result of an asynchronous operation.
func (a *Application) logRequestResult(request Request, rejection *Failure) {
	fields := requestResultLog{
		RequestID: request.ID, Command: request.Command,
		OperationID: request.OperationID, SourceOperationID: request.SourceOperationID,
		TaskID: request.TaskID, SetupID: request.SetupID, PathCount: len(request.Paths),
		Accepted: rejection == nil,
	}
	if rejection != nil {
		fields.ErrorCode = rejection.Code
	}
	switch request.Command {
	case "pickup":
		if in := request.Pickup; in != nil {
			switch in.Action {
			case pickup.Open, pickup.Close, pickup.Read:
				fields.Action, fields.Generation = in.Action, in.Generation
			}
		}
	case "account":
		if request.Account != nil && accountHandlerFor(account.Operation(request.Account.Action)) != nil {
			fields.Action = request.Account.Action
		}
	case "switch_relay", "retry_relay_revocations":
		fields.RelayOrigin = endpointOrigin(request.RelayURL)
	case "configure":
		if request.Setup != nil {
			fields.SetupID = request.Setup.ID
			if edit := request.Setup.Preference; edit != nil {
				switch edit.Action {
				case "enable", "disable", "remove":
					fields.Action = edit.Action
					fields.RelayOrigin = endpointOrigin(edit.Value)
				case "frontend":
					fields.Action = edit.Action
					fields.FrontendOrigin = endpointOrigin(edit.Value)
				case "mode", "community_nodes":
					fields.Action = edit.Action
				}
			} else {
				fields.RelayOrigin = endpointOrigin(request.Setup.RelayURL)
				fields.FrontendOrigin = endpointOrigin(request.Setup.FrontURL)
			}
		}
	case "receive_open", "receive_retry_session", "receive_browse", "receive_download", "receive_refresh_retained":
		if request.Receive != nil {
			// Never log user-supplied URLs, separate keys, destination paths, or filenames.
			fields.SessionID = request.Receive.SessionID
			fields.SelectionMode = request.Receive.SelectionMode
			fields.PathCount = len(request.Receive.Paths)
			fields.NodeOverrideCount = len(request.Receive.IncludeDirectoryIDs) +
				len(request.Receive.IncludeFileIDs) +
				len(request.Receive.ExcludeDirectoryIDs) +
				len(request.Receive.ExcludeFileIDs)
		}
	}
	a.deps.log("host.request_result", fields)
}

func (a *Application) logReceiveSessionState(view *ReceiveSessionView) {
	if view == nil {
		a.deps.log("host.receive_session_state", map[string]any{"state": "cleared"})
		return
	}
	fields := map[string]any{
		"session_id":   view.SessionID,
		"state":        view.State,
		"loading_page": view.BrowseLoading != nil,
		"root_loaded":  view.RootLoaded,
		"page_index":   view.PageIndex,
		"page_count":   view.PageCount,
		"entry_count":  len(view.Entries),
	}
	if view.ContentPath != "" {
		fields["content_path"] = view.ContentPath
	}
	if view.SingleFileSourceChanged {
		fields["single_file_source_changed"] = true
	}
	if view.Error != nil {
		fields["error_code"] = view.Error.Code
		if view.Error.EngineCode != "" {
			fields["engine_error_code"] = view.Error.EngineCode
		}
	}
	if view.PageError != nil {
		fields["page_error_code"] = view.PageError.Failure.Code
		if view.PageError.Failure.EngineCode != "" {
			fields["page_error_engine_code"] = view.PageError.Failure.EngineCode
		}
		fields["page_error_retryable"] = view.PageError.Retryable
	}
	a.deps.log("host.receive_session_state", fields)
}

func (a *Application) logReceiveState(view ReceiveView) {
	fields := map[string]any{
		"operation_id":         view.OperationID,
		"attempt":              view.Attempt,
		"started_attempt":      view.StartedAttempt,
		"receive_operation_id": view.ReceiveOperationID,
		"session_id":           view.SessionID,
		"state":                view.State,
		"continuation":         view.Continuation,
		"content_path":         view.ContentPath,
		"discovered_files":     view.DiscoveredFiles,
		"published_files":      view.PublishedFiles,
		"checkpoint_progress":  view.CheckpointProgress,
		"completed_bytes":      view.CompletedBytes,
		"pending_resume_bytes": view.PendingResumeBytes,
	}
	if view.Attention != "" {
		fields["attention"] = view.Attention
	}
	if view.Error != nil {
		fields["error_code"] = view.Error.Code
		if view.Error.EngineCode != "" {
			fields["engine_error_code"] = view.Error.EngineCode
		}
	}
	if view.CleanupError != nil {
		fields["cleanup_error_code"] = view.CleanupError.Code
		if view.CleanupScope != "" {
			fields["cleanup_scope"] = view.CleanupScope
		}
		if view.CleanupError.EngineCode != "" {
			fields["cleanup_engine_error_code"] = view.CleanupError.EngineCode
		}
	}
	a.deps.log("host.receive_state", fields)
}

func (a *Application) logReceivePauseOverriddenLocked(
	tr *receiveTransferRecord,
	result *engine.TaskResult[engine.ReceiveResult],
) {
	if a.deps.log == nil {
		return
	}
	rec := result.Value.Recovery
	fields := map[string]any{
		"operation_id":      tr.id,
		"state":             tr.state,
		"continuation":      tr.continuation,
		"needs_inspection":  tr.needsInspection,
		"cleanup_pending":   rec.CleanupPending(),
		"has_cleanup_error": result.CleanupError != nil,
		"retryable":         rec.Retryable(),
		"can_retry":         tr.canRetry,
	}
	if !tr.receiveOpID.IsZero() {
		fields["receive_operation_id"] = encodeIdentity(tr.receiveOpID[:])
	}
	if tr.err != nil {
		fields["error_code"] = tr.err.Code
		if tr.err.EngineCode != "" {
			fields["engine_error_code"] = tr.err.EngineCode
		}
	}
	if tr.cleanupErr != nil {
		fields["cleanup_error_code"] = tr.cleanupErr.Code
		if scope := projectCleanupScope(tr.cleanupErr, tr.cleanupScope); scope != "" {
			fields["cleanup_scope"] = scope
		}
		if tr.cleanupErr.EngineCode != "" {
			fields["cleanup_engine_error_code"] = tr.cleanupErr.EngineCode
		}
	}
	a.deps.log("host.receive_pause_overridden", fields)
}

func (a *Application) logReceiveCommandIdempotent(
	command, operationID, reason string,
	state ReceiveTransferState,
) {
	if a.deps.log == nil {
		return
	}
	fields := map[string]any{
		"command":      command,
		"operation_id": operationID,
		"reason":       reason,
	}
	if state != "" {
		fields["state"] = state
	}
	a.deps.log("host.receive_command_idempotent", fields)
}

func (a *Application) logReceiveStop(stop engine.ReceiveStopEvidence) {
	fields := map[string]any{"share_stop": stop.Source.String()}
	if !stop.Instance.IsZero() {
		fields["share_instance_id"] = diagnostics.EncodeIdentity(stop.Instance[:])
	}
	a.deps.log("host.receive_stop_confirmed", fields)
}

// The host view uses hex IDs. Include the engine's encoding so traces can
// be joined even when a historical task has no active desktop session.
type checkpointRef struct {
	viewID string
	id     receivecontract.OperationID
	share  catalog.ShareInstance
}

func (tr *receiveTransferRecord) checkpointRef() checkpointRef {
	return checkpointRef{tr.id, tr.receiveOpID, tr.shareInstance}
}

func (ret *retainedReceiveRecord) checkpointRef() checkpointRef {
	return checkpointRef{ret.id, ret.opID, ret.shareInstance}
}

func (ref checkpointRef) fields() map[string]any {
	fields := map[string]any{
		"operation_id":         ref.viewID,
		"receive_operation_id": encodeIdentity(ref.id[:]),
		"operation":            diagnostics.EncodeIdentity(ref.id[:]),
	}
	if !ref.share.IsZero() {
		fields["share_instance_id"] = diagnostics.EncodeIdentity(ref.share[:])
	}
	return fields
}

func (a *Application) logCheckpointDecision(ref checkpointRef, assessment engine.ReceiveStopAssessment, action, reason string) {
	fields := ref.fields()
	fields["share_stop"] = assessment.Source.String()
	fields["relay_coverage"] = assessment.RelayCoverage()
	fields["action"] = action
	fields["reason"] = reason
	a.deps.log("host.receive_stopped_checkpoint_decision", fields)
}

func (a *Application) logProtectedCheckpoint(ret *retainedReceiveRecord, assessment engine.ReceiveStopAssessment) {
	reason := "inspection_required"
	switch {
	case ret.running:
		reason = "output_busy"
	case ret.state == recovery.OperationCleanupPending:
		reason = "cleanup_pending"
	case ret.cleanupErr != nil:
		reason = "previous_cleanup_error"
	}
	a.logCheckpointDecision(ret.checkpointRef(), assessment, "retain", reason)
}

func (a *Application) logEngineCheckpoint(tr *receiveTransferRecord, result *engine.TaskResult[engine.ReceiveResult], assessment engine.ReceiveStopAssessment) {
	rec := result.Value.Recovery
	fields := tr.checkpointRef().fields()
	fields["share_stop"] = assessment.Source.String()
	fields["relay_coverage"] = assessment.RelayCoverage()
	fields["evidence_reason"] = assessment.Reason()
	fields["retention"] = rec.Retention.String()
	fields["inspection_required"] = rec.NeedsInspection()
	fields["cleanup_scope"] = result.Value.CleanupScope.String()
	a.deps.log("host.receive_stopped_checkpoint_settled", fields)
}

func (a *Application) logCheckpointDiscard(ref checkpointRef, report recovery.DiscardReport, outcome receiveDiscardOutcome, err error, rootChanged bool) {
	fields := ref.fields()
	fields["status"] = string(report.Status)
	if rootChanged {
		fields["root_changed"] = true
	}
	switch outcome {
	case receiveDiscardRetired:
		if report.Status == recovery.Discarded {
			fields["cleanup_result"] = "removed"
		} else {
			fields["cleanup_result"] = "already_absent"
		}
	case receiveDiscardConfirmationRequired:
		fields["cleanup_result"] = "confirmation_required"
	case receiveDiscardIncomplete:
		fields["cleanup_result"] = "pending"
	case receiveDiscardFailed:
		fields["cleanup_result"] = "failed"
	}
	if err != nil {
		f := engineFailure(receiveDiscardFailedCode, err)
		fields["error_code"] = f.Code
		fields["engine_error_code"] = f.EngineCode
	}
	a.deps.log("host.receive_retained_discard_settled", fields)
}

func (a *Application) logDiscardSettledWithError(
	operationID string,
	receiveOpID receivecontract.OperationID,
	status recovery.DiscardStatus,
	err error,
) {
	if a.deps.log == nil || err == nil {
		return
	}
	f := engineFailure(receiveDiscardFailedCode, err)
	a.deps.log("host.receive_discard_settled_with_error", map[string]any{
		"operation_id":         operationID,
		"receive_operation_id": encodeIdentity(receiveOpID[:]),
		"report_status":        string(status),
		"error_code":           f.Code,
		"engine_error_code":    f.EngineCode,
	})
}

func (a *Application) logReceiveDeliveryReconciledLocked(tr *receiveTransferRecord, previous ReceiveTransferState) {
	if a.deps.log == nil {
		return
	}
	a.deps.log("host.receive_delivery_reconciled", map[string]any{
		"operation_id":           tr.id,
		"receive_operation_id":   encodeIdentity(tr.receiveOpID[:]),
		"previous_state":         previous,
		"state":                  tr.state,
		"attention":              tr.attention,
		"published_bytes":        tr.publishedBytes,
		"source_omitted_entries": tr.sourceOmittedEntries,
	})
}

func (a *Application) logReceiveInspectionClearedLocked(
	tr *receiveTransferRecord,
	retainedState recovery.OperationState,
	clearedCleanupCode string,
) {
	if a.deps.log == nil {
		return
	}
	fields := map[string]any{
		"operation_id":         tr.id,
		"receive_operation_id": encodeIdentity(tr.receiveOpID[:]),
		"retained_state":       retainedState.String(),
		"state":                tr.state,
		"cleared_output_error": clearedCleanupCode != "",
	}
	if clearedCleanupCode != "" {
		fields["cleared_cleanup_error_code"] = clearedCleanupCode
	}
	a.deps.log("host.receive_inspection_cleared", fields)
}

func (a *Application) logReceiveRedownloadDiscardFailed(
	operationID string,
	oldOpID receivecontract.OperationID,
	f *Failure,
) {
	if a.deps.log == nil || f == nil {
		return
	}
	a.deps.log("host.receive_redownload_discard_failed", map[string]any{
		"operation_id":         operationID,
		"receive_operation_id": encodeIdentity(oldOpID[:]),
		"error_code":           f.Code,
		"engine_error_code":    f.EngineCode,
	})
}

func (a *Application) logReceiveBlockedAttemptSettled(
	tr *receiveTransferRecord,
	blockingOp receivecontract.OperationID,
) {
	if a.deps.log == nil {
		return
	}
	a.deps.log("host.receive_blocked_attempt_settled", map[string]any{
		"operation_id":          tr.id,
		"blocking_operation_id": encodeIdentity(blockingOp[:]),
		"needs_inspection":      tr.needsInspection,
	})
}

func (a *Application) logShareState(share Share) {
	// The control snapshot contains the read key and selected files. Support
	// logs only need the lifecycle fields and identities used for correlation.
	fields := map[string]any{
		"operation_id": share.OperationID, "task_id": share.TaskID,
		"state": share.State, "blocking": share.Blocking,
	}
	addShareErrorLogFields(fields, share.Error)
	if p := share.Pickup; p != nil {
		fields["pickup_generation"] = p.Generation
		fields["pickup_mode"] = p.Mode
		fields["pickup_phase"] = p.Phase
		fields["pickup_suspended"] = p.Suspended
		fields["pickup_problem"] = p.Problem
		fields["pickup_confirmed"] = p.Confirmed
	}
	if share.Omissions != nil && share.Omissions.Count > 0 {
		fields["omitted_count"] = share.Omissions.Count
	}
	if share.Result != nil {
		fields["outcome"] = share.Result.Outcome
		fields["stop_reason"] = share.Result.StopReason
	}
	a.deps.log("host.share_state", fields)
}

func addShareErrorLogFields(fields map[string]any, failure *Failure) {
	if failure == nil {
		return
	}
	fields["error_code"] = failure.Code
	if failure.EngineCode != "" {
		fields["engine_error_code"] = failure.EngineCode
	}
	if invalid := failure.SourceInvalidName; invalid != nil {
		if invalid.Reason != "" {
			fields["invalid_name_reason"] = invalid.Reason
		}
		if invalid.CodePoint != "" {
			fields["invalid_name_code_point"] = invalid.CodePoint
		}
	}
	if failure.ConfigFailure != nil {
		fields["config_error_op"] = failure.ConfigFailure.Operation
		fields["config_error_kind"] = failure.ConfigFailure.Kind
	}
}

func (a *Application) logSetupResult(event string) {
	setup := a.setup
	fields := map[string]any{
		"setup_id": setup.ID, "operation_id": setup.OperationID,
		"relay_origin": endpointOrigin(setup.RelayURL), "state": setup.State,
		"last_step":      a.setupDiagnostics.lastStep,
		"frontend_saved": setup.FrontendSaved, "relay_saved": setup.RelaySaved,
		"relay_removed":      setup.RelayRemoved,
		"revocation_pending": setup.RevocationPending,
		"relay_operation":    setup.RelayOperation,
	}
	if progress := a.setupDiagnostics.lastProgress; progress != "" {
		fields["last_progress"] = progress
	}
	if setup.Error != nil {
		fields["error_code"] = setup.Error.Code
		if setup.Error.ConnectionProblem != "" {
			fields["connection_problem"] = setup.Error.ConnectionProblem
		}
		fields["suggest_access_key"] = setup.SuggestAccessKey
	}
	a.deps.log(event, fields)
}

func endpointOrigin(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	// User-supplied URLs can carry credentials outside their origin.
	origin, err := urlhost.Origin(parsed)
	if err != nil {
		return ""
	}
	return origin
}

func (target receiveRecoveryTarget) logFields() map[string]any {
	var rowID string
	if target.restored != nil {
		rowID = target.restored.id
	} else {
		rowID = target.owner.id
	}
	return map[string]any{
		"operation_id":         rowID,
		"receive_operation_id": encodeIdentity(target.opID[:]),
		"recovery_version":     target.version,
	}
}

func (a *Application) logInterruptedResumeLookup(target receiveRecoveryTarget) {
	fields := target.logFields()
	fields["state"] = target.owner.state
	a.deps.log("host.receive_interrupted_resume_lookup", fields)
}

func (a *Application) logReceiveLookupFailed(target receiveRecoveryTarget, err error) {
	f := engineFailure("retained_lookup_failed", err)
	fields := target.logFields()
	fields["error_code"] = f.Code
	fields["engine_error_code"] = f.EngineCode
	a.deps.log("host.receive_retained_lookup_failed", fields)
}
