package desktop

import (
	"bytes"
	"errors"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/windshare/windshare/adapters/filesystem"
	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/link"
	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/recovery"
	"github.com/windshare/windshare/host/desktop/internal/filereview"
)

const (
	receiveSelectionAll   = "all"
	receiveSelectionPaths = "paths"
	receiveSelectionNodes = "nodes"
)

func (a *Application) receiveDownloadLocked(request Request) (string, error) {
	if a.closing {
		return "", engine.ErrClosed
	}
	if !validOperation(request.OperationID) {
		return "", errors.New("operation_id must contain 1–128 bytes")
	}
	// Client IDs must never occupy a host-generated row, even before discovery.
	if strings.HasPrefix(request.OperationID, retainedViewIDPrefix) {
		return "", errors.New("operation_id is reserved for recovered downloads")
	}
	if request.Receive == nil {
		return "", errors.New("receive payload is required")
	}
	digest, err := a.receiveCommandDigest(request)
	if err != nil {
		return "", errors.New("invalid receive payload")
	}
	if existing, exists := a.receives[request.OperationID]; exists {
		if existing.hasRequestDigest && existing.requestDigest == digest {
			a.logReceiveCommandIdempotent("receive_download", request.OperationID, "already_registered", existing.state)
			return existing.id, nil
		}
		return "", errors.New("receive operation_id already belongs to another download")
	}
	if previous, seen := a.receiveDownloadReceipts.lookup(request.OperationID); seen {
		if previous.digest == digest {
			a.logReceiveCommandIdempotent("receive_download", request.OperationID, "already_accepted", "")
			return previous.transferID, nil
		}
		return "", errors.New("receive operation_id already belongs to another download")
	}
	if a.deps.startReceive == nil {
		return "", errors.New("receive is unavailable in this host")
	}
	input := request.Receive
	absDest, ok, err := resolveDestinationRoot(input.Destination)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", requestError{code: "invalid_destination", err: errors.New("destination folder is required")}
	}

	sessionRec, capability, connectivity, err := a.resolveDownloadSourceLocked(input)
	if err != nil {
		return "", err
	}

	only, selection, err := buildReceiveSelection(input)
	if err != nil {
		return "", requestError{code: "invalid_selection", err: err}
	}
	rules := canonicalReceiveSelection(only, selection)

	var shareInstance catalog.ShareInstance
	if sessionRec != nil {
		shareInstance = sessionRec.shareInstance
	}
	transferID, err := a.deduplicateReceiveDownloadLocked(
		request.OperationID, input.SessionID, sessionRec, shareInstance, capability, connectivity, absDest, rules,
	)
	if err != nil {
		return "", err
	}
	if transferID != "" {
		a.receiveDownloadReceipts.record(request.OperationID, receiveDownloadReceipt{digest: digest, transferID: transferID})
		return transferID, nil
	}
	if len(a.receives) >= maximumOperations {
		return "", errors.New("application operation limit reached")
	}

	name, kind := resolveReceiveDisplayMeta(input, sessionRec, only)
	tr := &receiveTransferRecord{
		id:               request.OperationID,
		hasRequestDigest: true,
		requestDigest:    digest,
		sessionID:        input.SessionID,
		shareInstance:    shareInstance,
		singleFileShare:  sessionRec != nil && sessionRec.singleFile != nil,
		capability:       capability,
		connectivity:     connectivity,
		only:             only,
		selection:        selection,
		selectionRules:   rules,
		displayName:      name,
		displayKind:      kind,
		destinationRoot:  absDest,
		createdAt:        time.Now(),
		state:            ReceiveTransferPreparing,
	}
	a.receives[tr.id] = tr
	a.receiveDownloadReceipts.record(tr.id, receiveDownloadReceipt{digest: digest, transferID: tr.id})
	a.launchReceiveTransferLocked(tr, engine.ReceiveRequest{Admission: engine.ReceiveCreateOrResume}, sessionRec)
	return tr.id, nil
}

func (a *Application) resolveDownloadSourceLocked(input *ReceiveInput) (*receiveSessionRecord, link.Link, engine.ConnectivityPolicy, error) {
	if input.SessionID == "" {
		connectivity, err := parseConnectivityOrDefault(input.Connectivity)
		if err != nil {
			return nil, link.Link{}, 0, requestError{code: "invalid_connectivity", err: err}
		}
		capability, err := engine.ResolveReceiveLink(engine.ReceiveLinkInput{
			URL:         strings.TrimSpace(input.URL),
			SeparateKey: strings.TrimSpace(input.SeparateKey),
		})
		if err != nil {
			return nil, link.Link{}, 0, classifyReceiveLinkError(err)
		}
		return nil, capability, connectivity, nil
	}
	rec := a.receiveSessions[input.SessionID]
	if rec == nil || rec.capability == nil {
		return nil, link.Link{}, 0, errors.New("receive session not found")
	}
	if rec.state == ReceiveSessionStopped || a.isShareInstanceStoppedLocked(rec.shareInstance) {
		return nil, link.Link{}, 0, requestError{code: "share_stopped", err: errors.New("share has ended")}
	}
	if rec.state == ReceiveSessionFailed {
		return nil, link.Link{}, 0, errors.New("receive session is no longer active")
	}
	if a.isSessionSingleFileSourceChangedLocked(rec) {
		return nil, link.Link{}, 0, receiveNeedsNewLinkError()
	}
	connectivity, ok, err := parseOptionalConnectivity(input)
	if err != nil {
		return nil, link.Link{}, 0, err
	}
	if !ok {
		connectivity = rec.connectivity
	}
	return rec, rec.capability.Clone(), connectivity, nil
}

func buildReceiveSelection(input *ReceiveInput) ([]string, *transfer.SelectionRules, error) {
	mode := strings.TrimSpace(input.SelectionMode)
	switch mode {
	case "", receiveSelectionAll:
		return nil, nil, nil
	case receiveSelectionPaths:
		if len(input.Paths) == 0 {
			return nil, nil, errors.New("paths selection requires at least one path")
		}
		if _, err := transfer.NewPathSelectionRules(input.Paths); err != nil {
			return nil, nil, err
		}
		return append([]string(nil), input.Paths...), nil, nil
	case receiveSelectionNodes:
		overrides, err := decodeNodeSelectionOverrides(input)
		if err != nil {
			return nil, nil, err
		}
		rules, err := transfer.NewSelectionRules(input.DefaultSelected, overrides)
		if err != nil {
			return nil, nil, err
		}
		if !rules.HasSelection() {
			return nil, nil, errors.New("nodes selection must select at least one item")
		}
		return nil, &rules, nil
	default:
		return nil, nil, errors.New("unsupported selection_mode")
	}
}

func decodeNodeSelectionOverrides(input *ReceiveInput) ([]transfer.SelectionOverride, error) {
	total := len(input.IncludeDirectoryIDs) + len(input.IncludeFileIDs) +
		len(input.ExcludeDirectoryIDs) + len(input.ExcludeFileIDs)
	overrides := make([]transfer.SelectionOverride, 0, total)
	for _, group := range []struct {
		ids      []string
		selected bool
	}{
		{input.IncludeDirectoryIDs, true},
		{input.ExcludeDirectoryIDs, false},
	} {
		for _, raw := range group.ids {
			id, err := decodeDirectoryID(raw)
			if err != nil {
				return nil, err
			}
			overrides = append(overrides, transfer.SelectionOverride{DirectoryID: id, Selected: group.selected})
		}
	}
	for _, group := range []struct {
		ids      []string
		selected bool
	}{
		{input.IncludeFileIDs, true},
		{input.ExcludeFileIDs, false},
	} {
		for _, raw := range group.ids {
			id, err := decodeFileID(raw)
			if err != nil {
				return nil, err
			}
			overrides = append(overrides, transfer.SelectionOverride{FileID: id, Selected: group.selected})
		}
	}
	return overrides, nil
}

func canonicalReceiveSelection(only []string, selection *transfer.SelectionRules) transfer.SelectionRules {
	if selection != nil {
		return *selection
	}
	if len(only) > 0 {
		rules, _ := transfer.NewPathSelectionRules(only)
		return rules
	}
	rules, _ := transfer.NewSelectionRules(true, nil)
	return rules
}

func resolveReceiveDisplayMeta(input *ReceiveInput, rec *receiveSessionRecord, only []string) (name, kind string) {
	name = strings.TrimSpace(input.DisplayName)
	kind = strings.TrimSpace(input.DisplayKind)
	if name == "" {
		switch {
		case len(only) == 1:
			name = path.Base(only[0])
		case len(only) > 1:
			name = path.Base(only[0])
		case rec != nil && rec.singleFile != nil:
			name = rec.singleFile.Name
		case rec != nil && len(rec.breadcrumbs) == 1 && rec.breadcrumbs[0].Name != "":
			name = rec.breadcrumbs[0].displayName()
		case rec != nil && len(rec.breadcrumbs) == 1 && len(rec.entries) == 1:
			name = rec.entries[0].Name
		default:
			name = "Shared files"
		}
	}
	if kind == "" {
		switch {
		case strings.TrimSpace(input.SelectionMode) == receiveSelectionNodes:
			kind = "selection"
		case len(only) > 1:
			kind = "selection"
		case len(only) == 1:
			kind = "file"
		case rec != nil && rec.singleFile != nil:
			kind = "file"
		default:
			kind = "directory"
		}
	}
	return name, kind
}

// deduplicateReceiveDownloadLocked enforces single ownership per logical
// (shareInstance, destinationRoot, selection) target so re-triggering an active,
// pausing, paused, or retained download never forks a conflicting record.
func (a *Application) deduplicateReceiveDownloadLocked(
	requestOpID, sessionID string,
	sessionRec *receiveSessionRecord,
	shareInstance catalog.ShareInstance,
	capability link.Link,
	connectivity engine.ConnectivityPolicy,
	absDest string,
	rules transfer.SelectionRules,
) (string, error) {
	if shareInstance.IsZero() {
		return "", nil
	}
	if existing := a.findMatchingReceiveLocked(shareInstance, absDest, rules); existing != nil {
		switch {
		case existing.running() && !existing.pauseRequested:
			a.deps.log("host.receive_download_deduplicated", map[string]any{
				"reason": "already_running", "existing_operation_id": existing.id, "requested_operation_id": requestOpID,
			})
			return existing.id, nil
		case existing.running() && existing.pauseRequested:
			existing.restartOnSettle = &receiveRestartRequest{sessionID: sessionID, capability: capability, connectivity: connectivity}
			a.deps.log("host.receive_download_deduplicated", map[string]any{
				"reason": "queued_after_pause", "existing_operation_id": existing.id, "requested_operation_id": requestOpID,
			})
			return existing.id, nil
		case existing.discarding():
			return "", a.blockedReceiveLocked(existing.id, errors.New("receive transfer is busy"))
		case existing.continuation == ReceiveContinuationShareStopped || a.isShareInstanceStoppedLocked(shareInstance):
			return "", requestError{
				code: "share_stopped",
				err:  errors.New("share has ended"),
			}
		case a.isSingleFileSourceChangedInstanceLocked(shareInstance):
			a.deps.log("host.receive_download_deduplicated", map[string]any{
				"reason": "single_file_source_changed", "existing_operation_id": existing.id, "requested_operation_id": requestOpID,
			})
			return "", receiveNeedsNewLinkError()
		case existing.attention != "":
			a.deps.log("host.receive_download_deduplicated", map[string]any{
				"reason": "needs_attention", "existing_operation_id": existing.id,
				"requested_operation_id": requestOpID, "attention": existing.attention,
			})
			return "", a.blockedReceiveLocked(existing.id, receiveNeedsAttentionError())
		case existing.canRetry && !existing.continuation.cannotContinueOnLink() && existing.retention.HasRetainedOutput():
			a.restartReceiveTransferLocked(existing, sessionID, capability, connectivity)
			a.deps.log("host.receive_download_deduplicated", map[string]any{
				"reason": "resumed_existing", "existing_operation_id": existing.id, "requested_operation_id": requestOpID,
			})
			return existing.id, nil
		case !existing.retention.HasRetainedOutput():
			// An idle attempt without an owned on-disk operation must defer to
			// any authoritative retained operation discovered in the same root
			// (blocking cleanup/running records reject synchronously; resumable
			// records promote and replace the obsolete attempt shell).
			if id, err := a.deduplicateRetainedDownloadLocked(requestOpID, sessionRec, shareInstance, connectivity, absDest, rules); id != "" || err != nil {
				if err == nil {
					delete(a.receives, existing.id)
				}
				return id, err
			}
			reason := "restarted_failed"
			if existing.canRetry {
				reason = "resumed_existing"
			}
			a.restartReceiveTransferLocked(existing, sessionID, capability, connectivity)
			a.deps.log("host.receive_download_deduplicated", map[string]any{
				"reason": reason, "existing_operation_id": existing.id, "requested_operation_id": requestOpID,
			})
			return existing.id, nil
		default:
			return "", a.blockedReceiveLocked(existing.id, requestError{
				code: "receive_requires_attention",
				err:  errors.New("unfinished download requires redownload or discard before starting again"),
			})
		}
	}
	if a.isShareInstanceStoppedLocked(shareInstance) {
		a.deps.log("host.receive_download_deduplicated", map[string]any{
			"reason": "share_stopped", "requested_operation_id": requestOpID,
		})
		return "", requestError{
			code: "share_stopped",
			err:  errors.New("share has ended"),
		}
	}
	if a.isSingleFileSourceChangedInstanceLocked(shareInstance) {
		a.deps.log("host.receive_download_deduplicated", map[string]any{
			"reason": "single_file_source_changed", "requested_operation_id": requestOpID,
		})
		return "", receiveNeedsNewLinkError()
	}
	return a.deduplicateRetainedDownloadLocked(requestOpID, sessionRec, shareInstance, connectivity, absDest, rules)
}

func (a *Application) deduplicateRetainedDownloadLocked(
	requestOpID string,
	sessionRec *receiveSessionRecord,
	shareInstance catalog.ShareInstance,
	connectivity engine.ConnectivityPolicy,
	absDest string,
	rules transfer.SelectionRules,
) (string, error) {
	var resumable, attention *retainedReceiveRecord
	for _, ret := range a.retainedOps {
		if ret.shareInstance != shareInstance || !sameDestinationRoot(ret.root, absDest) ||
			ret.selection == nil || !ret.selection.Equal(rules) {
			continue
		}
		if a.isRetainedDiscardingLocked(ret) {
			a.deps.log("host.receive_download_deduplicated", map[string]any{
				"reason": "retained_discarding", "existing_operation_id": ret.id, "requested_operation_id": requestOpID,
			})
			return "", a.blockedReceiveLocked(ret.id, errors.New("receive transfer is busy"))
		}
		if ret.running {
			a.deps.log("host.receive_download_deduplicated", map[string]any{
				"reason": "retained_running", "existing_operation_id": ret.id, "requested_operation_id": requestOpID,
			})
			return "", a.blockedReceiveLocked(ret.id, receiveAlreadyRunningError())
		}
		switch ret.state {
		case recovery.OperationIncomplete, recovery.OperationResumable:
			// Multiple attempts may have matching selections. Preserve the
			// deterministic order of the recovery inventory across refreshes.
			if resumable == nil || bytes.Compare(ret.opID[:], resumable.opID[:]) < 0 {
				resumable = ret
			}
		case recovery.OperationCleanupPending, recovery.OperationNeedsAttention:
			if attention == nil || bytes.Compare(ret.opID[:], attention.opID[:]) < 0 {
				attention = ret
			}
		}
	}
	if resumable != nil && sessionRec != nil {
		a.deps.log("host.receive_download_deduplicated", map[string]any{
			"reason": "promoted_retained", "existing_operation_id": resumable.id, "requested_operation_id": requestOpID,
		})
		if err := a.promoteRetainedTransferLocked(resumable, connectivity, true, ""); err != nil {
			return "", a.blockedReceiveLocked(resumable.id, err)
		}
		return resumable.id, nil
	}
	if attention != nil {
		a.deps.log("host.receive_download_deduplicated", map[string]any{
			"reason": "retained_needs_attention", "existing_operation_id": attention.id,
			"requested_operation_id": requestOpID, "attention": string(attention.attention),
		})
		return "", a.blockedReceiveLocked(attention.id, receiveNeedsAttentionError())
	}
	return "", nil
}

// ownsOutputLifecycle reports whether a transfer record still owns an active,
// retryable, or disk-backed operation that download deduplication must protect.
// A finalized selection stays released throughout scratch cleanup. Single-file
// drift is enforced independently of dismissible transfer history.
func (tr *receiveTransferRecord) ownsOutputLifecycle() bool {
	if tr.hasFinalizedDelivery() {
		return false
	}
	if tr.running() || tr.discarding() {
		return true
	}
	if tr.retention.HasRetainedOutput() || tr.attention != "" {
		return true
	}
	return tr.continuation != ReceiveContinuationSourceChanged
}

func (a *Application) findMatchingReceiveLocked(
	shareInstance catalog.ShareInstance,
	absDest string,
	rules transfer.SelectionRules,
) *receiveTransferRecord {
	var idleMatch *receiveTransferRecord
	for _, tr := range a.receives {
		if !tr.ownsOutputLifecycle() || tr.shareInstance != shareInstance ||
			!sameDestinationRoot(tr.destinationRoot, absDest) || !tr.selectionRules.Equal(rules) {
			continue
		}
		if tr.running() || tr.discarding() {
			return tr
		}
		if idleMatch == nil || tr.createdAt.After(idleMatch.createdAt) {
			idleMatch = tr
		}
	}
	return idleMatch
}

// A promoted row owns its inventory even when the default directory changes.
func (a *Application) receiveConflictsLocked(id string) (filereview.Inventory, receivecontract.OperationID) {
	if tr := a.receives[id]; tr != nil {
		if tr.canReadRecovery() && !tr.hasFinalizedDelivery() {
			return tr.conflicts, tr.receiveOpID
		}
	} else if ret := a.retainedOps[id]; ret != nil && !ret.running && !a.isRetainedDiscardingLocked(ret) && ret.delivery == nil {
		return ret.conflicts, ret.opID
	}
	return filereview.Inventory{}, receivecontract.OperationID{}
}

func (a *Application) receiveConflictPageLocked(request Request) Message {
	reply := Message{Version: ProtocolVersion, ID: request.ID}
	conflicts, _ := a.receiveConflictsLocked(request.OperationID)
	if request.ConflictPage != nil {
		reply.ConflictPage = conflicts.Page(*request.ConflictPage)
	}
	if len(reply.ConflictPage) == 0 {
		reply.Error = failure("receive_conflicts_changed", errors.New("file conflicts no longer available"))
	}
	a.logRequestResult(request, reply.Error)
	return reply
}

func (a *Application) restartFileCheckpointLocked(request Request) error {
	conflicts, op := a.receiveConflictsLocked(request.OperationID)
	if !conflicts.CanRestart(request.RestartCheckpoint) {
		return requestError{code: "receive_discard_target_changed", err: errors.New("file checkpoint is no longer available")}
	}
	a.deps.log("host.receive_restart_checkpoint", map[string]any{"operation_id": request.OperationID, "receive_operation_id": encodeIdentity(op[:])})
	return a.receiveResumeLocked(request)
}

// The approval belongs to one attempt. A subsequent click or unrelated
// download must never inherit permission to replace the old checkpoint.
func (tr *receiveTransferRecord) resumeRequest(checkpoint string) engine.ReceiveRequest {
	if !tr.retention.HasRetainedOutput() || tr.receiveOpID.IsZero() {
		return engine.ReceiveRequest{Admission: engine.ReceiveCreateOrResume}
	}
	req := engine.ReceiveRequest{Admission: engine.ReceiveResumeExisting, OperationID: tr.receiveOpID}
	if checkpoint != "" {
		req.Output = filesystem.FilesystemOutput{RootPath: tr.destinationRoot, RestartCheckpoint: checkpoint}
	}
	return req
}

func (a *Application) restartReceiveTransferLocked(
	tr *receiveTransferRecord,
	sessionID string,
	capability link.Link,
	connectivity engine.ConnectivityPolicy,
) {
	tr.capability = capability
	tr.connectivity = connectivity
	tr.createdAt = time.Now()
	if sessionID != "" {
		tr.sessionID = sessionID
	}
	candidate := a.findAttachableSessionLocked(tr.sessionID, tr.shareInstance, tr.connectivity)
	if candidate != nil {
		tr.sessionID = candidate.id
	}
	a.resetReceiveForRestartLocked(tr)
	a.launchReceiveTransferLocked(tr, tr.resumeRequest(""), candidate)
}

func (a *Application) evictSupersededReceiveOpLocked(owner *receiveTransferRecord) {
	for id, other := range a.receives {
		if other == owner || other.running() || other.discarding() || other.state == ReceiveTransferCompleted {
			continue
		}
		if !other.receiveOpID.IsZero() && other.receiveOpID == owner.receiveOpID &&
			sameDestinationRoot(other.destinationRoot, owner.destinationRoot) {
			delete(a.receives, id)
			a.deps.log("host.receive_operation_reclaimed", map[string]any{
				"owner_operation_id":   owner.id,
				"evicted_operation_id": id,
				"receive_operation_id": encodeIdentity(owner.receiveOpID[:]),
			})
		}
	}
}

// resolveDestinationRoot validates and canonicalizes a native destination
// directory without trimming leading or trailing whitespace: Windows
// distinguishes trailing Unicode spaces (such as U+00A0 or U+3000) and POSIX
// distinguishes ASCII spaces from their trimmed spellings.
func resolveDestinationRoot(raw string) (string, bool, error) {
	if strings.TrimSpace(raw) == "" {
		return "", false, nil
	}
	absDest, err := filepath.Abs(raw)
	if err != nil {
		return "", false, requestError{code: "invalid_destination", err: err}
	}
	return filepath.Clean(absDest), true, nil
}

func sameDestinationRoot(left, right string) bool {
	l, r := filepath.Clean(left), filepath.Clean(right)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(l, r)
	}
	return l == r
}

func (a *Application) isSingleFileTransferLocked(tr *receiveTransferRecord) bool {
	if tr == nil {
		return false
	}
	if tr.singleFileShare {
		return true
	}
	if tr.sessionID != "" {
		if rec := a.receiveSessions[tr.sessionID]; rec != nil && rec.singleFile != nil {
			return true
		}
	}
	if !tr.shareInstance.IsZero() {
		if a.receiveStage != nil && a.receiveStage.shareInstance == tr.shareInstance && a.receiveStage.singleFile != nil {
			return true
		}
		for _, rec := range a.receiveSessions {
			if rec.shareInstance == tr.shareInstance && rec.singleFile != nil {
				return true
			}
		}
	}
	return false
}

func (a *Application) isSingleFileSourceChangedInstanceLocked(instance catalog.ShareInstance) bool {
	if instance.IsZero() {
		return false
	}
	_, changed := a.sourceChangedSingleFiles[instance]
	return changed
}

func (a *Application) isSessionSingleFileSourceChangedLocked(rec *receiveSessionRecord) bool {
	if rec == nil || rec.singleFile == nil {
		return false
	}
	return rec.singleFileSourceChanged || a.isSingleFileSourceChangedInstanceLocked(rec.shareInstance)
}

// markSingleFileSourceChangedLocked promotes confirmed source drift on a
// single-file share to host authority so downloads, previews, and idle/retained
// transfer recovery stay disabled even after Dismiss or reopening the same link.
func (a *Application) markSingleFileSourceChangedLocked(
	instance catalog.ShareInstance,
	sessionID string,
	source string,
) bool {
	changed := false
	if !instance.IsZero() {
		if _, already := a.sourceChangedSingleFiles[instance]; !already {
			a.sourceChangedSingleFiles[instance] = struct{}{}
			changed = true
		}
	}
	if a.markSingleFileSessionsSourceChangedLocked(instance, sessionID) {
		changed = true
	}
	if a.markSingleFileTransfersSourceChangedLocked(instance, sessionID) {
		changed = true
	}
	if changed {
		fields := map[string]any{"source": source}
		if sessionID != "" {
			fields["session_id"] = sessionID
		}
		if !instance.IsZero() {
			fields["share_instance"] = encodeIdentity(instance[:])
		}
		a.deps.log("host.receive_single_file_source_changed", fields)
	}
	return changed
}

func (a *Application) markSingleFileSessionsSourceChangedLocked(
	instance catalog.ShareInstance,
	sessionID string,
) bool {
	changed := markSingleFileSessionDrifted(a.receiveStage, instance, sessionID)
	for _, rec := range a.receiveSessions {
		if markSingleFileSessionDrifted(rec, instance, sessionID) {
			changed = true
		}
	}
	return changed
}

func markSingleFileSessionDrifted(
	rec *receiveSessionRecord,
	instance catalog.ShareInstance,
	sessionID string,
) bool {
	if rec == nil || rec.singleFile == nil || rec.singleFileSourceChanged {
		return false
	}
	matchesSession := sessionID != "" && rec.id == sessionID
	matchesInstance := !instance.IsZero() && rec.shareInstance == instance
	if !matchesSession && !matchesInstance {
		return false
	}
	rec.singleFileSourceChanged = true
	return true
}

func (a *Application) markSingleFileTransfersSourceChangedLocked(
	instance catalog.ShareInstance,
	sessionID string,
) bool {
	changed := false
	for _, tr := range a.receives {
		if tr.state == ReceiveTransferCompleted || !matchesSingleFileTransferScope(tr, instance, sessionID) {
			continue
		}
		tr.restartOnSettle = nil
		if tr.running() || tr.continuation == ReceiveContinuationShareStopped {
			continue
		}
		if tr.continuation != ReceiveContinuationSourceChanged || tr.canRetry || tr.retryableAfterInspection || tr.restartReusableBytes != 0 || tr.state == ReceiveTransferPaused {
			tr.continuation = ReceiveContinuationSourceChanged
			tr.canRetry = false
			tr.retryableAfterInspection = false
			tr.restartReusableBytes = 0
			if tr.state == ReceiveTransferPaused {
				tr.state = stoppedPausedTransferState(tr.publishedFiles, tr.hasLocalFault())
			}
			changed = true
		}
	}
	return changed
}

func matchesSingleFileTransferScope(
	tr *receiveTransferRecord,
	instance catalog.ShareInstance,
	sessionID string,
) bool {
	if !instance.IsZero() {
		return tr.shareInstance == instance
	}
	return sessionID != "" && tr.sessionID == sessionID
}

func (a *Application) recordReceivePreviewSourceChanged(
	sessionID string,
	fileID catalog.FileID,
	expectedSize *uint64,
) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closing {
		return
	}
	var rec *receiveSessionRecord
	if sessionID != "" {
		rec = a.receiveSessions[sessionID]
	} else {
		rec = a.receiveStage
	}
	if rec == nil || rec.closed || rec.singleFile == nil {
		return
	}
	if rec.singleFile.NodeID != encodeIdentity(fileID[:]) {
		return
	}
	if expectedSize != nil && rec.singleFile.Size != nil && *expectedSize != *rec.singleFile.Size {
		return
	}
	if a.markSingleFileSourceChangedLocked(rec.shareInstance, rec.id, "preview") {
		a.snapshotLocked()
	}
}
