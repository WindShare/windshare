package engine

import (
	"context"
	"io"
	"time"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/downloadmetrics"
	"github.com/windshare/windshare/core/link"
	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/engine/internal/receive"
	"github.com/windshare/windshare/engine/internal/task"
)

type ReceivePhase = receive.Phase

const (
	ReceivePreparing    = receive.PhasePreparing
	ReceiveRunning      = receive.PhaseRunning
	ReceiveReconnecting = receive.PhaseReconnecting
	ReceiveStopping     = receive.PhaseStopping
	ReceiveFinished     = receive.PhaseFinished
)

// ReceiveSnapshot exposes authoritative receive task state aligned with
// ShareTask.Snapshot. Result is present only after Done closes.
type ReceiveSnapshot struct {
	State               TaskState
	Phase               ReceivePhase
	ShareInstance       catalog.ShareInstance
	Operation           receivecontract.OperationID
	Job                 transfer.TransferJobID
	Destination         string
	DestinationAdjusted bool
	Progress            transfer.ReceiveProgressSnapshot
	ContentPath         ContentPath
	BytesPerSecond      uint64
	Connectivity        downloadmetrics.Snapshot
	Result              *TaskResult[ReceiveResult]
}

func (current *ReceiveTask) Snapshot() ReceiveSnapshot {
	select {
	case <-current.Done():
		return current.terminalSnapshot()
	default:
	}
	snapshot := projectReceiveSnapshot(current.tracker.Snapshot())
	snapshot.State = current.State()
	if snapshot.State == TaskStopping {
		snapshot.Phase = ReceiveStopping
	}
	select {
	case <-current.Done():
		return current.terminalSnapshot()
	default:
	}
	return snapshot
}

func (current *ReceiveTask) terminalSnapshot() ReceiveSnapshot {
	snapshot := projectReceiveSnapshot(current.tracker.Snapshot())
	result, _ := current.Wait(context.Background())
	snapshot.Result = &result
	snapshot.State = TaskFinished
	snapshot.Phase = ReceiveFinished
	snapshot.BytesPerSecond = 0
	if !result.Value.ShareInstance.IsZero() {
		snapshot.ShareInstance = result.Value.ShareInstance
	}
	if !result.Value.Operation.IsZero() {
		snapshot.Operation = result.Value.Operation
	}
	if !result.Value.Job.IsZero() {
		snapshot.Job = result.Value.Job
	}
	if result.Value.Destination != "" {
		snapshot.Destination = result.Value.Destination
	}
	snapshot.DestinationAdjusted = result.Value.DestinationAdjusted
	snapshot.Progress = result.Value.Transfer.Progress
	snapshot.Connectivity = result.Value.Connectivity
	return snapshot
}

func projectReceiveSnapshot(state receive.Snapshot) ReceiveSnapshot {
	var path ContentPath
	if state.ContentPath != 0 {
		path = translateContentPath(state.ContentPath)
	}
	return ReceiveSnapshot{
		Phase:               state.Phase,
		ShareInstance:       state.ShareInstance,
		Operation:           state.Operation,
		Job:                 state.Job,
		Destination:         state.Destination,
		DestinationAdjusted: state.DestinationAdjusted,
		Progress:            state.Progress,
		ContentPath:         path,
		BytesPerSecond:      state.BytesPerSecond,
		Connectivity:        state.Connectivity,
	}
}

type ReceiveSessionState = receive.SessionState

const (
	ReceiveSessionConnecting   = receive.SessionConnecting
	ReceiveSessionConnected    = receive.SessionConnected
	ReceiveSessionReconnecting = receive.SessionReconnecting
	ReceiveSessionStopped      = receive.SessionStopped
	ReceiveSessionFailed       = receive.SessionFailed
	ReceiveSessionClosed       = receive.SessionClosed
)

type ReceiveCatalogScanProgress = receive.CatalogScanProgress
type ReceiveSessionResult = receive.SessionResult
type ReceiveDirectoryPage = receive.DirectoryPage

type FilePreviewKind = receive.FilePreviewKind
type FilePreviewMode = receive.FilePreviewMode
type FilePreviewRequest = receive.FilePreviewRequest
type FilePreviewMeta = receive.FilePreviewMeta

const (
	FilePreviewImage     = receive.FilePreviewImage
	FilePreviewText      = receive.FilePreviewText
	FilePreviewManual    = receive.FilePreviewManual
	FilePreviewAutoPhoto = receive.FilePreviewAutoPhoto
)

var (
	ErrPreviewUnsupported     = receive.ErrPreviewUnsupported
	ErrPreviewTooLarge        = receive.ErrPreviewTooLarge
	ErrPreviewRevisionChanged = receive.ErrPreviewRevisionChanged
	ErrPreviewAutoDeferred    = receive.ErrPreviewAutoDeferred
	ErrPreviewCorrupt         = receive.ErrPreviewCorrupt
)

type ReceiveSessionRequest struct {
	Capability   link.Link
	Connectivity ConnectivityPolicy
	WaitTimeout  time.Duration
	Diagnostics  diagnostics.Sink
}

type ReceiveSessionSnapshot struct {
	State          ReceiveSessionState
	TaskState      TaskState
	ShareInstance  catalog.ShareInstance
	SyntheticRoot  catalog.DirectoryID
	Connectivity   ConnectivityPolicy
	ContentPath    ContentPath
	ScanProgress   *ReceiveCatalogScanProgress
	ReconnectCause *Failure
	Stop           ReceiveStopEvidence
	Failure        *Failure
	Error          error
	Result         *TaskResult[ReceiveSessionResult]
}

// ReceiveSession owns a joined share connection for progressive directory
// browsing and zero-rehandshake download attachment.
type ReceiveSession struct {
	*Task[ReceiveSessionResult]
	internal *receive.Session
}

func (engine *Engine) OpenReceiveSession(ctx context.Context, request ReceiveSessionRequest) (*ReceiveSession, error) {
	capability := cloneLink(request.Capability)
	known, discovery, resolveErr := engine.network.Resolve(capability)
	if resolveErr != nil {
		return nil, resolveErr
	}
	connectivity := request.Connectivity
	if connectivity == 0 {
		connectivity = ConnectivityAuto
	}
	injected := engine.config.Receive
	dependencies := receive.Dependencies{
		Clock:          injected.Clock,
		ReceiverDial:   receiveDial(injected.ReceiverDial),
		Recovery:       injected.Recovery.native(),
		PeerFactory:    injected.PeerFactory,
		Connectivity:   engine.connectivity,
		Capacity:       engine.receiveCapacity,
		ResolvedRelays: known,
		Discovery:      discovery,
		RelayAliases:   engine.network.VerifiedAliases,
		ICEPool:        engine.network.ICEPool,
		SleepInhibitor: engine.config.SleepInhibitor,
	}
	session, err := receive.NewSession(receive.SessionRequest{
		Capability:   capability,
		Connectivity: connectivity,
		WaitTimeout:  request.WaitTimeout,
		Diagnostics:  request.Diagnostics,
	}, dependencies)
	if err != nil {
		return nil, err
	}
	current, err := startWorkflow(engine, ctx, "receive_session", request.Diagnostics, func(ctx context.Context, control task.Control) task.Completion[receive.SessionResult] {
		return session.Run(ctx, control)
	})
	if err != nil {
		return nil, err
	}
	return &ReceiveSession{Task: current, internal: session}, nil
}

func (session *ReceiveSession) Snapshot() ReceiveSessionSnapshot {
	select {
	case <-session.Done():
		return session.terminalSnapshot()
	default:
	}
	snapshot := projectReceiveSessionSnapshot(session.internal.Snapshot())
	snapshot.TaskState = session.State()
	select {
	case <-session.Done():
		return session.terminalSnapshot()
	default:
	}
	return snapshot
}

func (session *ReceiveSession) terminalSnapshot() ReceiveSessionSnapshot {
	snapshot := projectReceiveSessionSnapshot(session.internal.Snapshot())
	result, _ := session.Wait(context.Background())
	snapshot.Result = &result
	snapshot.TaskState = TaskFinished
	if snapshot.Failure == nil && result.Outcome != OutcomeCancelled {
		if cause := result.PrimaryOrCleanupError(); cause != nil {
			if described, ok := DescribeFailure(cause); ok {
				snapshot.Failure = &described
			}
			snapshot.Error = cause
		}
	}
	return snapshot
}

func (session *ReceiveSession) ListDirectoryPage(
	ctx context.Context,
	directory catalog.DirectoryID,
	pageIndex uint32,
	forceRefresh bool,
) (ReceiveDirectoryPage, error) {
	return session.internal.ListDirectoryPage(ctx, directory, pageIndex, forceRefresh)
}

// BrowseErrorRetryable reports whether retrying a failed directory browse on
// this live share link can plausibly succeed.
func BrowseErrorRetryable(err error) bool {
	if err == nil || !receive.BrowseErrorRetryable(err) {
		return false
	}
	if described, ok := DescribeFailure(err); ok {
		switch described.Code {
		case FailureSourceChanged,
			FailureShareStopped,
			FailureRelayStopped,
			FailureRelayNotFound,
			FailureRelayAccessDenied,
			FailureCapabilityInvalid:
			return false
		}
	}
	return true
}

func (session *ReceiveSession) StreamFilePreview(
	ctx context.Context,
	request FilePreviewRequest,
	onReady func(FilePreviewMeta) (io.Writer, error),
) error {
	return session.internal.StreamFilePreview(ctx, request, onReady)
}

func (session *ReceiveSession) Close() {
	session.Cancel()
}

func projectReceiveSessionSnapshot(state receive.SessionSnapshot) ReceiveSessionSnapshot {
	var path ContentPath
	if state.ContentPath != 0 {
		path = translateContentPath(state.ContentPath)
	}
	var failure *Failure
	if state.Err != nil {
		if described, ok := DescribeFailure(state.Err); ok {
			failure = &described
		}
	}
	return ReceiveSessionSnapshot{
		State:          state.State,
		ShareInstance:  state.ShareInstance,
		SyntheticRoot:  state.SyntheticRoot,
		Connectivity:   state.Connectivity,
		ContentPath:    path,
		ScanProgress:   state.ScanProgress,
		ReconnectCause: proxyRepairFailure(state.ReconnectCause),
		Stop:           state.Stop,
		Failure:        failure,
		Error:          state.Err,
	}
}
