package desktop

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/link"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/host/desktop/internal/pickup"
)

type receiveSessionHandle interface {
	ID() engine.TaskID
	Snapshot() engine.ReceiveSessionSnapshot
	Changes() <-chan struct{}
	Done() <-chan struct{}
	Observations() <-chan engine.Observation
	ListDirectoryPage(ctx context.Context, directory catalog.DirectoryID, pageIndex uint32, forceRefresh bool) (engine.ReceiveDirectoryPage, error)
	StreamFilePreview(ctx context.Context, request engine.FilePreviewRequest, onReady func(engine.FilePreviewMeta) (io.Writer, error)) error
	Close()
}

type engineReceiveSessionAdapter struct {
	session *engine.ReceiveSession
}

func (a *engineReceiveSessionAdapter) ID() engine.TaskID { return a.session.ID() }
func (a *engineReceiveSessionAdapter) Snapshot() engine.ReceiveSessionSnapshot {
	return a.session.Snapshot()
}
func (a *engineReceiveSessionAdapter) Changes() <-chan struct{} { return a.session.Changes() }
func (a *engineReceiveSessionAdapter) Done() <-chan struct{}    { return a.session.Done() }
func (a *engineReceiveSessionAdapter) Observations() <-chan engine.Observation {
	return a.session.Observations()
}
func (a *engineReceiveSessionAdapter) ListDirectoryPage(ctx context.Context, directory catalog.DirectoryID, pageIndex uint32, forceRefresh bool) (engine.ReceiveDirectoryPage, error) {
	return a.session.ListDirectoryPage(ctx, directory, pageIndex, forceRefresh)
}
func (a *engineReceiveSessionAdapter) StreamFilePreview(ctx context.Context, request engine.FilePreviewRequest, onReady func(engine.FilePreviewMeta) (io.Writer, error)) error {
	return a.session.StreamFilePreview(ctx, request, onReady)
}
func (a *engineReceiveSessionAdapter) Close() { a.session.Close() }

type receiveSessionRecord struct {
	id                      string
	state                   ReceiveSessionState
	pendingURL              string
	capability              *link.Link
	connectivity            engine.ConnectivityPolicy
	shareInstance           catalog.ShareInstance
	syntheticRoot           catalog.DirectoryID
	contentPath             engine.ContentPath
	breadcrumbs             []ReceiveBreadcrumb
	currentDirectory        catalog.DirectoryID
	pageIndex               uint32
	pageCount               uint32
	rootBrowseStarted       bool
	rootLoaded              bool
	activeBrowse            *browseLoadState
	failedBrowse            *browseTarget
	omittedCount            uint64
	entries                 []ReceiveEntryView
	singleFile              *ReceiveEntryView
	singleFileSourceChanged bool
	pageError               *ReceivePageError
	err                     *Failure

	stageActive     bool
	stageCtx        context.Context
	stageCancel     context.CancelFunc
	activeTransfers int
	closed          bool
	handle          receiveSessionHandle
	openCancel      context.CancelFunc
	browseCancel    context.CancelFunc
	browseSeq       uint64
}

func (r *receiveSessionRecord) attachable() bool {
	if r == nil || r.closed || r.capability == nil || r.handle == nil {
		return false
	}
	switch r.state {
	case ReceiveSessionConnecting, ReceiveSessionConnected, ReceiveSessionReconnecting:
		return true
	default:
		return false
	}
}

func (a *Application) nextReceiveSessionIDLocked() string {
	a.receiveSessionSeq++
	return fmt.Sprintf("rs:%d", a.receiveSessionSeq)
}

func (a *Application) receiveStageCommandLocked(request Request) error {
	if a.closing {
		return engine.ErrClosed
	}
	switch request.Command {
	case "receive_open":
		return a.receiveOpenLocked(request.Receive)
	case "receive_retry_session":
		return a.retryReceiveSessionLocked(request.Receive)
	case "receive_close_session":
		a.detachReceiveStageLocked()
		return nil
	default:
		return errors.New("unknown receive session command")
	}
}

func (a *Application) receiveOpenLocked(input *ReceiveInput) error {
	if input == nil {
		return errors.New("receive payload is required")
	}
	connectivity, err := parseConnectivityOrDefault(input.Connectivity)
	if err != nil {
		return requestError{code: "invalid_connectivity", err: err}
	}
	if input.Pickup != nil {
		return a.startPickupLocked(input, connectivity)
	}
	rawURL := strings.TrimSpace(input.URL)
	if rawURL == "" && a.receiveStage != nil && a.receiveStage.state == ReceiveSessionNeedsKey {
		rawURL = a.receiveStage.pendingURL
	}
	if rawURL == "" {
		return requestError{code: "invalid_receive_link", err: errors.New("share link is required")}
	}
	capability, err := engine.ResolveReceiveLink(engine.ReceiveLinkInput{
		URL: rawURL, SeparateKey: strings.TrimSpace(input.SeparateKey),
	})
	if errors.Is(err, engine.ErrReceiveKeyRequired) {
		rec := a.replaceReceiveStageLocked(ReceiveSessionNeedsKey, connectivity)
		rec.pendingURL = rawURL
		return nil
	}
	if err != nil {
		return classifyReceiveLinkError(err)
	}
	if a.deps.openReceiveSession == nil {
		return errors.New("receive is unavailable in this host")
	}
	rec := a.replaceReceiveStageLocked(ReceiveSessionConnecting, connectivity)
	a.joinReceiveLocked(rec, capability)
	return nil
}

func (a *Application) startPickupLocked(input *ReceiveInput, connectivity engine.ConnectivityPolicy) error {
	claim := input.Pickup
	code, err := engine.ParsePickupCode(claim.Code)
	if err != nil || input.URL != "" || input.SeparateKey != "" || input.SessionID != "" || (claim.Entry != pickup.Configured && claim.Entry != pickup.Official) {
		return requestError{code: "invalid_pickup_code", err: errors.New("invalid pickup request")}
	}
	if a.deps.pickup == nil || a.deps.openReceiveSession == nil {
		return requestError{code: "pickup_unsupported", err: engine.ErrPairingService}
	}
	rec := a.replaceReceiveStageLocked(ReceiveSessionPickingUp, connectivity)
	entry := claim.Entry
	a.deps.log("host.receive_pickup_started", map[string]any{"session_id": rec.id, "entry": entry})
	a.work.Go(func() {
		request := engine.PickupRequest{
			Code: code,
			CanAccept: func() bool {
				a.mu.Lock()
				defer a.mu.Unlock()
				return a.awaitingPickupLocked(rec)
			},
			Accept: func(capability link.Link) bool {
				a.mu.Lock()
				defer a.mu.Unlock()
				if !a.awaitingPickupLocked(rec) {
					return false
				}
				// The engine may acknowledge as soon as this returns. Retain the
				// authority and schedule JOIN in the same critical section.
				a.joinReceiveLocked(rec, capability)
				a.deps.log("host.receive_pickup_accepted", map[string]any{"session_id": rec.id})
				a.snapshotLocked()
				return true
			},
		}
		err := a.pickupAtEntry(rec.stageCtx, entry, request)
		a.mu.Lock()
		defer a.mu.Unlock()
		if !a.awaitingPickupLocked(rec) {
			return
		}
		rec.state = ReceiveSessionPickupFailed
		rec.err = &Failure{Code: pickup.FailureCode(err)}
		a.deps.log("host.receive_pickup_failed", map[string]any{"session_id": rec.id, "reason": rec.err.Code})
		a.snapshotLocked()
	})
	return nil
}

func (a *Application) awaitingPickupLocked(rec *receiveSessionRecord) bool {
	return !a.closing && a.receiveStage == rec && rec.state == ReceiveSessionPickingUp && rec.stageCtx.Err() == nil
}

func (a *Application) pickupAtEntry(ctx context.Context, entry pickup.Entry, request engine.PickupRequest) error {
	request.Frontend = a.deps.defaultFrontend
	if entry == pickup.Configured {
		// The preferences snapshot can still contain startup defaults. A settings
		// read failure must never silently route a custom pickup to the official site.
		settings, err := a.deps.load()
		if err != nil {
			return err
		}
		if settings.FrontURL != "" {
			request.Frontend = settings.FrontURL
		}
	}
	if request.Frontend == "" {
		return engine.ErrPairingService
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return a.deps.pickup(ctx, request)
}

func (a *Application) retryReceiveSessionLocked(input *ReceiveInput) error {
	prev := a.receiveStage
	if input == nil || prev == nil || prev.id != input.SessionID || prev.state != ReceiveSessionFailed || prev.capability == nil {
		return requestError{code: "receive_retry_unavailable", err: errors.New("receive session is no longer available for retry")}
	}
	// A new attempt gets its own identity. Old observers and downloads can finish
	// against the previous record without writing into the new browser.
	capability := prev.capability.Clone()
	rec := a.replaceReceiveStageLocked(ReceiveSessionConnecting, prev.connectivity)
	a.deps.log("host.receive_session_retry", map[string]any{"previous_session_id": prev.id, "session_id": rec.id})
	a.joinReceiveLocked(rec, capability)
	return nil
}

func (a *Application) replaceReceiveStageLocked(state ReceiveSessionState, connectivity engine.ConnectivityPolicy) *receiveSessionRecord {
	a.detachReceiveStageLocked()
	ctx, cancel := context.WithCancel(a.lifetime)
	rec := &receiveSessionRecord{
		id: a.nextReceiveSessionIDLocked(), state: state, connectivity: connectivity,
		stageActive: true, stageCtx: ctx, stageCancel: cancel,
	}
	a.receiveStage = rec
	return rec
}

func (a *Application) joinReceiveLocked(rec *receiveSessionRecord, capability link.Link) {
	rec.state = ReceiveSessionConnecting
	rec.capability = &capability
	a.receiveSessions[rec.id] = rec
	// A transfer may continue using this transport after the browser closes.
	openCtx, cancel := context.WithCancel(a.lifetime)
	rec.openCancel = cancel
	req := engine.ReceiveSessionRequest{
		Capability:   capability.Clone(),
		Connectivity: rec.connectivity,
		Diagnostics:  a.receiveDiagnosticsSink(),
	}
	a.work.Go(func() {
		defer clear(req.Capability.ReadSecret)
		handle, openErr := a.deps.openReceiveSession(openCtx, req)
		a.mu.Lock()
		if a.closing || rec.closed {
			a.mu.Unlock()
			if handle != nil {
				handle.Close()
			}
			return
		}
		if openErr != nil {
			cancel()
			rec.state = ReceiveSessionFailed
			rec.err = engineFailure("receive_session_failed", openErr)
		} else {
			rec.handle = handle
			a.applyReceiveSessionSnapshotLocked(rec, handle.Snapshot())
			a.readers.Add(1)
			go a.observeReceiveSession(rec, handle)
		}
		a.snapshotLocked()
		a.mu.Unlock()
	})
}

func (a *Application) dispatchReceiveCommandLocked(request Request) (bool, error) {
	switch request.Command {
	case "receive_open", "receive_retry_session", "receive_close_session":
		return true, a.receiveOnceLocked(request, a.receiveStageCommandLocked)
	case "receive_browse":
		return true, a.receiveBrowseLocked(request)
	case "receive_dismiss_page_error":
		return true, a.receiveDismissPageErrorLocked(request)
	case "receive_pause":
		return true, a.receivePauseLocked(request)
	case "receive_resume":
		if request.RestartCheckpoint != "" {
			return true, a.receiveOnceLocked(request, a.receiveDiscardCommandLocked)
		}
		return true, a.blockedReceiveLocked(request.OperationID, a.receiveResumeLocked(request))
	case "receive_redownload", "receive_discard":
		return true, a.receiveOnceLocked(request, a.receiveDiscardCommandLocked)
	case "receive_dismiss":
		return true, a.receiveDismissLocked(request)
	case "receive_clear_completed":
		return true, a.receiveClearCompletedLocked()
	case "receive_refresh_retained":
		return true, a.receiveRefreshRetainedLocked(request)
	default:
		return false, nil
	}
}

// receiveDiscardKind distinguishes in-flight discard reasons so manual discard
// replays and redownload pre-discard replays never conflate incompatible intents.
type receiveDiscardKind uint8

const (
	receiveDiscardNone receiveDiscardKind = iota
	receiveDiscardManual
	receiveDiscardAutoRetire
	receiveDiscardForRedownload
)

func (a *Application) receiveDiscardCommandLocked(request Request) error {
	var err error
	switch request.Command {
	case "receive_resume":
		err = a.restartFileCheckpointLocked(request)
	case "receive_redownload":
		err = a.admitReceiveRedownloadLocked(request)
	default:
		err = a.receiveDiscardLocked(request)
	}
	return a.blockedReceiveLocked(request.OperationID, err)
}

func (r Request) discardPolicy(id receivecontract.OperationID) (receivecontract.DiscardPolicy, error) {
	if r.Discard == nil {
		return receivecontract.DiscardIfNoProgress, nil
	}
	target := ""
	if !id.IsZero() {
		target = encodeIdentity(id[:])
	}
	if !r.Discard.Policy.Valid() || r.Discard.ReceiveOperationID != target ||
		(id.IsZero() && r.Discard.Policy == receivecontract.DiscardAllowProgressLoss) {
		return "", requestError{code: "receive_discard_target_changed", err: errors.New("discard requires the selected checkpoint")}
	}
	return r.Discard.Policy, nil
}

// A refusal leaves the transfer intact. The request ID lets the UI show one
// prompt even if snapshots are coalesced or an acknowledgement is replayed.
func (a *Application) discardPrompt(requestID, command, row string, id receivecontract.OperationID) *DiscardPrompt {
	a.deps.log("host.receive_discard_progress_at_risk", map[string]any{
		"request_id":           requestID,
		"command":              command,
		"operation_id":         row,
		"receive_operation_id": encodeIdentity(id[:]),
	})
	return &DiscardPrompt{RequestID: requestID, Command: command}
}

func (a *Application) receiveDismissLocked(request Request) error {
	if a.closing {
		return engine.ErrClosed
	}
	if !validOperation(request.OperationID) {
		return errors.New("operation_id must contain 1–128 bytes")
	}
	tr, ok := a.receives[request.OperationID]
	if !ok {
		if a.retainedOps[request.OperationID] != nil {
			return errors.New("transfer with retained partial data must be discarded instead of dismissed")
		}
		a.logReceiveCommandIdempotent("receive_dismiss", request.OperationID, "already_absent", "")
		return nil
	}
	if tr.running() || tr.discarding() {
		return errors.New("active receive transfer cannot be dismissed")
	}
	if tr.retention.HasRetainedOutput() {
		return errors.New("transfer with retained partial data must be discarded instead of dismissed")
	}
	delete(a.receives, tr.id)
	return nil
}

func (a *Application) receiveClearCompletedLocked() error {
	for id, tr := range a.receives {
		if tr.state == ReceiveTransferCompleted && !tr.running() && !tr.discarding() && !tr.retention.HasRetainedOutput() {
			delete(a.receives, id)
		}
	}
	return nil
}

func (a *Application) detachReceiveStageLocked() {
	rec := a.receiveStage
	if rec == nil {
		return
	}
	a.receiveStage = nil
	rec.stageActive = false
	if rec.stageCancel != nil {
		rec.stageCancel()
		rec.stageCancel = nil
	}
	if rec.browseCancel != nil {
		rec.browseCancel()
		rec.browseCancel = nil
	}
	rec.activeBrowse = nil
	a.releaseReceiveSessionIfUnusedLocked(rec)
}

func (a *Application) resolveReceivePreviewSession(sessionID string) (receiveSessionHandle, context.Context, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closing {
		return nil, nil, engine.ErrClosed
	}
	var rec *receiveSessionRecord
	if sessionID != "" {
		rec = a.receiveSessions[sessionID]
	} else {
		rec = a.receiveStage
	}
	if rec == nil || !rec.stageActive || !rec.attachable() || rec.stageCtx == nil {
		return nil, nil, errors.New("receive session is unavailable for preview")
	}
	if a.isSessionSingleFileSourceChangedLocked(rec) {
		return nil, nil, engine.ErrPreviewRevisionChanged
	}
	return rec.handle, rec.stageCtx, nil
}

func (a *Application) releaseReceiveSessionIfUnusedLocked(rec *receiveSessionRecord) {
	if rec == nil || rec.stageActive || rec.activeTransfers > 0 {
		return
	}
	if !rec.closed {
		rec.closed = true
		rec.clearAuthority()
		if rec.browseCancel != nil {
			rec.browseCancel()
			rec.browseCancel = nil
		}
		if rec.openCancel != nil {
			rec.openCancel()
			rec.openCancel = nil
		}
		if rec.handle != nil {
			rec.handle.Close()
		}
	}
	delete(a.receiveSessions, rec.id)
}

func (a *Application) isShareInstanceStoppedLocked(instance catalog.ShareInstance) bool {
	if instance.IsZero() {
		return false
	}
	_, stopped := a.senderStops[instance]
	return stopped
}

// A relay verdict ends only the observed link. Keep it just long enough to
// evaluate writers settling now and the next inventory of this destination.
// Separate attempts never contribute candidates to one another.
func (a *Application) applyReceiveStopLocked(stop engine.ReceiveStopEvidence, origin *receiveTransferRecord) {
	if stop.Source == engine.ReceiveShareStopUnconfirmed || (stop.Instance.IsZero() && stop.Scope.IsZero()) {
		return
	}
	if stop.Source == engine.ReceiveShareStopSender && !stop.Instance.IsZero() {
		a.senderStops[stop.Instance] = stop
	} else if a.discoveryRoot != "" && a.deps.listRetainedReceives != nil {
		a.pendingRetainedStops = append(a.pendingRetainedStops, stop)
	}
	a.logReceiveStop(stop)
	for _, tr := range a.receives {
		if tr == origin || tr.hasFinalizedDelivery() {
			continue
		}
		if tr.running() {
			same := !stop.Instance.IsZero() && stop.Instance == tr.shareInstance
			if stop.Instance.IsZero() || tr.shareInstance.IsZero() {
				same = stop.Scope.SameShare(tr.originalScope) || stop.Scope.SameShare(receivecontract.NewRecoveryScope(tr.capability))
			}
			if same {
				tr.pendingStops = append(tr.pendingStops, stop)
			}
			continue
		}
		a.applyCheckpointStopLocked(tr, stop)
	}
	for _, ret := range a.retainedOps {
		a.retireStoppedRetainedLocked(ret, stop)
	}
}

func (a *Application) applyCheckpointStopLocked(tr *receiveTransferRecord, stop engine.ReceiveStopEvidence) {
	if tr.hasFinalizedDelivery() {
		return
	}
	assessment := stop.Assess(tr.shareInstance, tr.originalScope)
	if !assessment.Covered() {
		if tr.retention == engine.ReceiveRetentionCheckpoints && stop.Related(tr.shareInstance, tr.originalScope) {
			a.logCheckpointDecision(tr.checkpointRef(), assessment, "retain", assessment.Reason())
		}
		// A pause can retain the original A+B checkpoint while its current A-only link ends.
		if tr.retention == engine.ReceiveRetentionCheckpoints && tr.canRetry && !tr.needsInspection && stop.Source == engine.ReceiveShareStopRelays &&
			stop.Covers(tr.shareInstance, receivecontract.NewRecoveryScope(tr.capability)) {
			a.requireReopenedLinkLocked(tr)
		}
		return
	}
	tr.restartOnSettle = nil
	tr.disableContinuation(ReceiveContinuationShareStopped)
	if tr.state == ReceiveTransferPaused {
		tr.state = stoppedPausedTransferState(tr.publishedFiles, tr.hasLocalFault())
	}
	a.retireStoppedTransferCheckpointLocked(tr, assessment)
}

func (a *Application) settlePendingStopsLocked(tr *receiveTransferRecord) {
	for _, stop := range tr.pendingStops {
		a.applyCheckpointStopLocked(tr, stop)
	}
	tr.pendingStops = nil
}

func (a *Application) receiveDiagnosticsSink() diagnostics.Sink {
	if a.deps.senderTrace != nil {
		return a.deps.senderTrace.captureSink()
	}
	return diagnostics.Sink{}
}

func (a *Application) backfillSessionTransferShareInstanceLocked(
	sessionID string,
	instance catalog.ShareInstance,
) {
	if sessionID == "" || instance.IsZero() {
		return
	}
	for _, tr := range a.receives {
		if tr.sessionID == sessionID {
			a.backfillTransferShareInstanceLocked(tr, instance, "session_snapshot")
		}
	}
}

func (a *Application) backfillTransferShareInstanceLocked(
	tr *receiveTransferRecord,
	instance catalog.ShareInstance,
	source string,
) {
	if tr == nil || !tr.shareInstance.IsZero() || instance.IsZero() {
		return
	}
	tr.shareInstance = instance
	if a.deps.log != nil {
		a.deps.log("host.receive_share_instance_backfilled", map[string]any{
			"operation_id":   tr.id,
			"share_instance": encodeIdentity(instance[:]),
			"source":         source,
		})
	}
}

func (a *Application) findAttachableSessionByInstanceLocked(instance catalog.ShareInstance) *receiveSessionRecord {
	if instance.IsZero() {
		return nil
	}
	if a.receiveStage != nil && a.receiveStage.attachable() && a.receiveStage.shareInstance == instance {
		return a.receiveStage
	}
	for _, rec := range a.receiveSessions {
		if rec.attachable() && rec.shareInstance == instance {
			return rec
		}
	}
	return nil
}

func (a *Application) findAttachableSessionLocked(
	sessionID string,
	instance catalog.ShareInstance,
	connectivity engine.ConnectivityPolicy,
) *receiveSessionRecord {
	if candidate := a.receiveSessions[sessionID]; candidate != nil && candidate.attachable() && candidate.connectivity == connectivity {
		return candidate
	}
	if instance.IsZero() {
		return nil
	}
	if a.receiveStage != nil && a.receiveStage.attachable() && a.receiveStage.shareInstance == instance && a.receiveStage.connectivity == connectivity {
		return a.receiveStage
	}
	for _, rec := range a.receiveSessions {
		if rec.attachable() && rec.shareInstance == instance && rec.connectivity == connectivity {
			return rec
		}
	}
	return nil
}

func (a *Application) detachTransferSessionLocked(tr *receiveTransferRecord) {
	rec := tr.attachedSession
	if rec == nil {
		return
	}
	tr.attachedSession = nil
	if rec.activeTransfers > 0 {
		rec.activeTransfers--
	}
	a.releaseReceiveSessionIfUnusedLocked(rec)
}

func receiveNeedsNewLinkError() error {
	return requestError{
		code: "receive_needs_new_link",
		err:  errors.New("changed items cannot be finished from this link; ask the sender for a new link"),
	}
}

func receiveAlreadyRunningError() error {
	return requestError{
		code:       "output_operation_already_running",
		engineCode: engine.FailureOutputOperationAlreadyRunning,
		err:        errors.New("this download is already running in this folder"),
	}
}

func receiveNeedsAttentionError() error {
	return requestError{
		code:       "output_needs_attention",
		engineCode: engine.FailureOutputNeedsAttention,
		err:        errors.New("existing unfinished data in the save folder needs cleanup before continuing"),
	}
}

func parseConnectivityOrDefault(raw string) (engine.ConnectivityPolicy, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return engine.ConnectivityAuto, nil
	}
	return engine.ParseConnectivityPolicy(trimmed)
}

func parseOptionalConnectivity(input *ReceiveInput) (engine.ConnectivityPolicy, bool, error) {
	if input == nil || strings.TrimSpace(input.Connectivity) == "" {
		return 0, false, nil
	}
	parsed, err := parseConnectivityOrDefault(input.Connectivity)
	if err != nil {
		return 0, false, requestError{code: "invalid_connectivity", err: err}
	}
	return parsed, true, nil
}

func classifyReceiveLinkError(err error) error {
	switch {
	case errors.Is(err, engine.ErrReceiveKeyRequired):
		return requestError{code: "receive_key_required", err: err}
	case errors.Is(err, engine.ErrInvalidReceiveKey):
		return requestError{code: "invalid_receive_key", err: err}
	case errors.Is(err, engine.ErrReceiveKeyMismatch):
		return requestError{code: "receive_key_mismatch", err: err}
	case errors.Is(err, engine.ErrReceiveKeyConflict):
		return requestError{code: "receive_key_conflict", err: err}
	default:
		return requestError{code: "invalid_receive_link", err: err}
	}
}

func encodeIdentity(raw []byte) string {
	return hex.EncodeToString(raw)
}

func decodeDirectoryID(raw string) (catalog.DirectoryID, error) {
	bytes, err := hex.DecodeString(strings.TrimSpace(raw))
	if err != nil {
		return catalog.DirectoryID{}, errors.New("invalid directory_id hex")
	}
	return catalog.DirectoryIDFromBytes(bytes)
}

func decodeFileID(raw string) (catalog.FileID, error) {
	bytes, err := hex.DecodeString(strings.TrimSpace(raw))
	if err != nil {
		return catalog.FileID{}, errors.New("invalid file_id hex")
	}
	return catalog.FileIDFromBytes(bytes)
}

func (r *receiveSessionRecord) clearAuthority() {
	if r.capability != nil {
		clear(r.capability.ReadSecret)
		r.capability = nil
	}
	r.pendingURL = ""
}
