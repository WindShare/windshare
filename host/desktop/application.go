package desktop

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/account"
	"github.com/windshare/windshare/engine/recovery"
	"github.com/windshare/windshare/engine/relayconfig"
	"github.com/windshare/windshare/engine/relayprofile"
	"github.com/windshare/windshare/engine/relaysetup"
	"github.com/windshare/windshare/host/desktop/internal/pickup"
)

const (
	maximumOperations       = 1024
	maximumOperationIDBytes = 128
)

type shareTask interface {
	pickup.Sender
	ID() engine.TaskID
	Snapshot() engine.ShareSnapshot
	Changes() <-chan struct{}
	Done() <-chan struct{}
	Observations() <-chan engine.Observation
	Cancel()
	CancelBeforeReady() bool
	StopShare()
	ExtendIdleTimeout(time.Duration) error
	StopForShutdown()
}

type accountService interface {
	Snapshot() (account.Snapshot, <-chan struct{})
	ReloadSelection(context.Context) error
	ObserveAccount() func()
	RefreshOnce(context.Context) (account.RefreshOutcome, error)
	RefreshProfile(context.Context, string, string) error
	Register(context.Context) error
	ResumeRegistration(context.Context) error
	Login(context.Context, string, string) error
	SetPassword(context.Context, string, string, string) error
	SetNickname(context.Context, string, string) error
	RequestProfileEmail(context.Context, string, string) error
	ConfirmProfileEmail(context.Context, string, string, string) error
	RequestEmail(context.Context, string) (account.Operation, error)
	VerifyEmailCodeForDelivery(context.Context, uint64, string) error
	RevokeCredential(context.Context, string, [16]byte) error
}

type dependencies struct {
	defaultFrontend       string
	networkUnavailability func() *engine.NetworkUnavailableError
	accounts              accountService
	redemption            RedemptionService
	start                 func(context.Context, engine.ShareRequest) (shareTask, error)
	pickup                func(context.Context, engine.PickupRequest) error
	openReceiveSession    func(context.Context, engine.ReceiveSessionRequest) (receiveSessionHandle, error)
	startReceive          func(context.Context, engine.ReceiveRequest, receiveSessionHandle) (receiveTaskHandle, error)
	listRetainedReceives  func(context.Context, string) (recovery.Snapshot, error)
	lookupRetainedReceive func(context.Context, string, receivecontract.OperationID) (*recovery.Operation, error)
	discardReceive        func(context.Context, string, receivecontract.OperationID, receivecontract.DiscardPolicy) (recovery.DiscardReport, error)
	close                 func(context.Context) error
	load                  func() (relayconfig.Config, error)
	relayRecovery         func() (relaysetup.Recovery, error)
	retryRelayRevocations func(context.Context, string) error
	setup                 func(context.Context, SetupInput, func(relaysetup.Progress)) (SetupResult, error)
	log                   func(string, any)
	addDropped            func(uint64)
	senderTrace           *senderTrace
}

type operationPhase interface{ operationPhase() }
type awaitingConfiguration struct {
	block   CreationBlock
	failure *Failure
}
type awaitingNetwork struct {
	block   CreationBlock
	failure *Failure
}
type awaitingAuthorization struct {
	authority     engine.ShareAuthorization
	rejectedGrant officialAuthorizationGrant
}
type admission struct{ cancelling bool }
type running struct {
	pickup           pickup.Control
	task             shareTask
	frontURL         string
	relayMode        relayprofile.IntentMode
	publicationError error
}
type terminal struct {
	result Completion
	error  *Failure
}

func (awaitingConfiguration) operationPhase() {}
func (awaitingNetwork) operationPhase()       {}
func (awaitingAuthorization) operationPhase() {}
func (admission) operationPhase()             {}
func (running) operationPhase()               {}
func (terminal) operationPhase()              {}

type operation struct {
	id                      string
	sourceOperationID       string
	paths                   []string
	requestedRelays         []string
	explicitRelays          []string
	createdAt               time.Time
	phase                   operationPhase
	cancel                  context.CancelCauseFunc
	officialFailureGrant    officialAuthorizationGrant
	officialFailureRecorded bool
}

// Application owns intents independently of connections, navigation and startup.
// Only committed state is observed; slow admission and setup never hold mu.
type Application struct {
	mu                       sync.Mutex
	sessionID                string
	snapshotValue            Snapshot
	operations               map[string]*operation
	deps                     dependencies
	closing                  bool
	work                     sync.WaitGroup
	readers                  sync.WaitGroup
	subscribers              map[*subscription]struct{}
	preferences              relayconfig.Preferences
	communityNotice          uint64
	relayRecoveryRevision    uint64
	setup                    SetupView
	setupDiagnostics         setupDiagnostics
	setupRequests            map[string]setupCommand
	interruptSetup           context.CancelCauseFunc
	connectAsGuest           func() bool
	consoleApproval          chan struct{}
	lifetime                 context.Context
	cancelLifetime           context.CancelFunc
	redemption               redemptionReceipt
	accountView              *AccountView
	accountReloads           chan string
	accountRequests          map[string][32]byte
	receiveStage             *receiveSessionRecord
	receiveSessions          map[string]*receiveSessionRecord
	receiveSessionSeq        uint64
	receives                 map[string]*receiveTransferRecord
	receiveDownloadReceipts  receiveReceipts[receiveDownloadReceipt]
	receiptKey               []byte
	receiveCommandReceipts   receiveReceipts[receiveCommandReceipt]
	senderStops              map[catalog.ShareInstance]engine.ReceiveStopEvidence
	pendingRetainedStops     []engine.ReceiveStopEvidence
	sourceChangedSingleFiles map[catalog.ShareInstance]struct{}
	discoveryRoot            string
	retainedScanSeq          uint64
	retainedScanError        *Failure
	retainedOps              map[string]*retainedReceiveRecord
	retainedDiscards         map[string]struct{}
}

func newApplication(sessionID string, deps dependencies) *Application {
	a := &Application{
		accountRequests:          make(map[string][32]byte),
		sessionID:                sessionID,
		operations:               make(map[string]*operation),
		deps:                     deps,
		subscribers:              make(map[*subscription]struct{}),
		setup:                    SetupView{State: "idle"},
		setupRequests:            make(map[string]setupCommand),
		receiveSessions:          make(map[string]*receiveSessionRecord),
		receives:                 make(map[string]*receiveTransferRecord),
		receiveDownloadReceipts:  newReceiveReceipts[receiveDownloadReceipt](maximumOperations),
		receiveCommandReceipts:   newReceiveReceipts[receiveCommandReceipt](maximumOperations),
		senderStops:              make(map[catalog.ShareInstance]engine.ReceiveStopEvidence),
		sourceChangedSingleFiles: make(map[catalog.ShareInstance]struct{}),
		retainedDiscards:         make(map[string]struct{}),
	}
	a.preferences = (relayconfig.Config{}).Preferences(deps.defaultFrontend)
	a.lifetime, a.cancelLifetime = context.WithCancel(context.Background())
	a.watchAccount()
	return a
}

func (a *Application) executePreferences(request Request) Message {
	settings, err := a.deps.load()
	a.mu.Lock()
	defer a.mu.Unlock()
	reply := Message{Version: ProtocolVersion, ID: request.ID}
	if err != nil {
		reply.Error = failure("settings_unavailable", err)
		return reply
	}
	a.preferences = settings.Preferences(a.deps.defaultFrontend)
	snapshot := a.snapshotLocked()
	reply.Snapshot = &snapshot
	return reply
}

// Recovery may be requested through a different command or browser session.
// Capture the last *started* attempt here, before a discard receipt can be replayed.
func (a *Application) blockedReceiveLocked(id string, err error) error {
	if err == nil {
		return nil
	}
	blocker := &ReceiveBlocker{TransferID: id, Revision: a.snapshotValue.Revision}
	if tr := a.receives[id]; tr != nil {
		blocker.StartedAttempt = tr.startedAttempt
		if !tr.receiveOpID.IsZero() {
			blocker.ReceiveOperationID = encodeIdentity(tr.receiveOpID[:])
		}
	} else if ret := a.retainedOps[id]; ret != nil {
		blocker.ReceiveOperationID = encodeIdentity(ret.opID[:])
	} else {
		return err
	}
	rejection, ok := errors.AsType[requestError](err)
	if !ok {
		rejection = requestError{code: "request_rejected", err: err}
	}
	rejection.blocker = blocker
	return rejection
}

func (a *Application) execute(request Request) Message {
	if request.Command == "preferences" {
		return a.executePreferences(request)
	}
	var loadedPreferences *relayconfig.Preferences
	var loadErr error
	if request.Command == "switch_relay" {
		// Load saved relays outside mu so validation uses current disk state
		// without blocking committed snapshot reads on filesystem I/O.
		settings, err := a.deps.load()
		if err != nil {
			loadErr = err
		} else {
			preferences := settings.Preferences(a.deps.defaultFrontend)
			loadedPreferences = &preferences
		}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	reply := Message{Version: ProtocolVersion, ID: request.ID}
	var err error
	switch request.Command {
	case "pickup":
		reply.PickupCode, err = a.controlPickup(request)
	case "receive_download":
		reply.DownloadTransferID, err = a.receiveDownloadLocked(request)
	case "receive_conflict_page":
		// A drawer read is private to its requester and must not publish a snapshot.
		return a.receiveConflictPageLocked(request)
	case "set_sender_trace":
		err = a.setSenderTrace(request)
	case "reload_account_selection":
		err = a.requestAccountReload(request.ID)
	case "redeem_supershare_code":
		err = a.redeemSuperShare(request)
	case "account":
		err = a.accountCommand(request)
	case "create":
		err = a.create(request)
	case "repeat":
		err = a.repeat(request)
	case "configure":
		err = a.configure(request)
	case "confirm_console":
		err = a.confirmConsole(request.SetupID)
	case "guest_setup":
		err = a.guestSetup(request.SetupID)
	case "cancel_setup":
		err = a.cancelSetupRequest(request.SetupID)
	case "resume":
		err = a.resume(request.OperationID, resumeWithCurrentSelection)
	case "use_saved_settings":
		err = a.resume(request.OperationID, resumeWithSavedSettings)
	case "switch_relay":
		err = a.switchRelay(request.OperationID, request.RelayURL, loadedPreferences, loadErr)
	case "cancel":
		err = a.cancel(request.OperationID)
	case "stop", "extend_idle_timeout":
		err = a.controlShare(request)
	case "list":
	case "query":
		if _, ok := a.operations[request.OperationID]; !ok {
			err = errors.New("creation operation not found")
		}
	default:
		var handled bool
		handled, err = a.dispatchReceiveCommandLocked(request)
		if !handled {
			err = errors.New("unknown host command")
		}
	}
	if err != nil {
		if reqErr, ok := errors.AsType[requestError](err); ok {
			reply.ReceiveBlocker = reqErr.blocker
			f := failure(reqErr.code, reqErr.err)
			if reqErr.engineCode != "" {
				f.EngineCode = string(reqErr.engineCode)
			}
			reply.Error = f
		} else {
			reply.Error = failure("request_rejected", err)
		}
	}
	if request.Command != "list" && request.Command != "query" {
		a.logRequestResult(request, reply.Error)
	}
	if err == nil && reply.PickupCode == nil {
		snapshot := a.snapshotLocked()
		reply.Snapshot = &snapshot
	}
	return reply
}

func (a *Application) watchCommunityNotices(notices <-chan struct{}) {
	a.readers.Go(func() {
		for {
			select {
			case <-a.lifetime.Done():
				return
			case <-notices:
				a.mu.Lock()
				a.communityNotice++
				a.snapshotLocked()
				a.mu.Unlock()
			}
		}
	})
}

func validOperation(id string) bool { return len(id) > 0 && len(id) <= maximumOperationIDBytes }

func (a *Application) controlPickup(request Request) (*pickup.Credential, error) {
	op := a.operations[request.OperationID]
	if a.closing || op == nil || request.Pickup == nil {
		return nil, pickup.ErrInactive
	}
	current, ok := op.phase.(running)
	if !ok || current.publicationError != nil || string(current.task.ID()) != request.TaskID {
		return nil, pickup.ErrInactive
	}
	state := current.task.Snapshot()
	if state.State != engine.TaskRunning || state.Startup != engine.ShareReadyReached || state.Result != nil {
		return nil, pickup.ErrInactive
	}
	code, err := current.pickup.Execute(current.task, request.ID, *request.Pickup)
	if errors.Is(err, pickup.ErrUnsupported) {
		return nil, requestError{code: "pickup_unsupported", err: err}
	}
	op.phase = current
	return code, err
}

func (a *Application) controlShare(request Request) error {
	for _, op := range a.operations {
		current, ok := op.phase.(running)
		if !ok || string(current.task.ID()) != request.TaskID {
			continue
		}
		if request.Command == "extend_idle_timeout" {
			return current.task.ExtendIdleTimeout(time.Duration(request.IdleHours) * time.Hour)
		}
		current.task.StopShare()
		return nil
	}
	return errors.New("share task not found")
}

func (a *Application) cancel(id string) error {
	if !validOperation(id) {
		return errors.New("operation_id is required")
	}
	op, ok := a.operations[id]
	if !ok {
		if a.closing {
			return engine.ErrClosed
		}
		if len(a.operations) >= maximumOperations {
			return errors.New("application operation limit reached")
		}
		// A cancellation can precede replay on another connection.
		op = &operation{id: id, createdAt: time.Now()}
		a.operations[id] = op
	}
	if a.setup.OperationID == id {
		a.stopSetupLocked(context.Canceled)
	}
	if op.cancel != nil {
		op.cancel(nil)
	}
	switch current := op.phase.(type) {
	case running:
		current.task.Cancel()
	case admission:
		op.phase = admission{cancelling: true}
	case terminal:
	default:
		op.phase = terminal{result: Completion{Outcome: OutcomeCancelled, StopReason: Cancelled}}
	}
	return nil
}

// Seal admission and withdraw links before waiting on control connections or
// enrollment cleanup. The latter can still need a live engine to revoke a grant.
func (a *Application) beginShutdown() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closing {
		return
	}
	a.closing = true
	var runningShares, admissions int
	for _, op := range a.operations {
		switch current := op.phase.(type) {
		case running:
			current.task.StopForShutdown()
			runningShares++
		case admission:
			if op.cancel != nil {
				op.cancel(engine.ErrApplicationClosed)
				admissions++
			}
		}
	}
	a.cancelLifetime()
	a.stopSetupLocked(engine.ErrApplicationClosed)
	a.deps.log("host.shutdown_started", map[string]any{
		"session_id": a.sessionID, "share_tasks": runningShares, "pending_admissions": admissions,
	})
}

func (a *Application) close() CloseResult {
	a.beginShutdown()
	a.mu.Lock()
	a.closeReceiveLocked()
	a.mu.Unlock()
	// Admission may be returning an engine handle. Join it before closing the
	// engine so no late worker can escape the application's ownership barrier.
	a.work.Wait()
	engineErr := a.deps.close(context.Background())
	result := CloseResult{Released: engineErr == nil, Err: engineErr}
	a.readers.Wait()
	a.deps.log("host.engine_joined", map[string]any{
		"session_id": a.sessionID, "released": result.Released, "error": errorText(result.Err),
	})
	return result
}

func (a *Application) closeReceiveLocked() {
	a.detachReceiveStageLocked()
	clear(a.receiptKey)
	for _, rec := range a.receiveSessions {
		rec.closed = true
		rec.clearAuthority()
		if rec.stageCancel != nil {
			rec.stageCancel()
			rec.stageCancel = nil
		}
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
	a.receiveStage = nil
	for _, tr := range a.receives {
		if tr.admitCancel != nil {
			tr.admitCancel()
		}
		if tr.task != nil {
			tr.task.Cancel()
		}
	}
}

// Receipts outlive transfer rows, including dismissed and coalesced downloads.
// Separate FIFOs keep operation IDs and request IDs in their own namespaces.
// The control client replays outstanding requests in order before new commands,
// so each window only needs to cover its bounded in-flight batch.
type receiveReceipts[T any] struct {
	limit   int
	order   []string
	head    int
	entries map[string]T
}

func newReceiveReceipts[T any](limit int) receiveReceipts[T] {
	return receiveReceipts[T]{limit: limit, entries: make(map[string]T)}
}

func (r *receiveReceipts[T]) lookup(id string) (T, bool) {
	receipt, ok := r.entries[id]
	return receipt, ok
}

func (r *receiveReceipts[T]) record(id string, receipt T) {
	if r.limit <= 0 {
		return
	}
	if r.entries == nil {
		r.entries = make(map[string]T)
	}
	if _, exists := r.entries[id]; !exists {
		if len(r.order) < r.limit {
			r.order = append(r.order, id)
		} else {
			delete(r.entries, r.order[r.head])
			r.order[r.head] = id
			r.head = (r.head + 1) % r.limit
		}
	}
	r.entries[id] = receipt
}

type receiveDigest [sha256.Size]byte

// Replaying the command must identify the same row even after it was dismissed.
type receiveDownloadReceipt struct {
	digest     receiveDigest
	transferID string
}

type receiveCommandReceipt struct {
	digest    receiveDigest
	rejection error
}

func (a *Application) receiveCommandDigest(request Request) (receiveDigest, error) {
	encoded, err := json.Marshal(struct {
		Command           string
		OperationID       string
		Receive           *ReceiveInput
		Discard           *DiscardIntent
		RestartCheckpoint string
	}{request.Command, request.OperationID, request.Receive, request.Discard, request.RestartCheckpoint})
	if err != nil {
		return receiveDigest{}, err
	}
	defer clear(encoded)
	if request.Receive == nil || request.Receive.Pickup == nil {
		return sha256.Sum256(encoded), nil
	}
	// A receipt for a nine-digit code must not be a reusable verifier.
	// The key lives only as long as this host's replay window.
	if a.receiptKey == nil {
		a.receiptKey = make([]byte, sha256.Size)
		rand.Read(a.receiptKey)
	}
	mac := hmac.New(sha256.New, a.receiptKey)
	mac.Write(encoded)
	var digest receiveDigest
	mac.Sum(digest[:0])
	return digest, nil
}

// Replaying an unacknowledged command must neither consume another code
// nor discard a later checkpoint. Keep rejections too, and let execute
// project the current snapshot instead of caching a stale reply.
func (a *Application) receiveOnceLocked(request Request, admit func(Request) error) error {
	digest, err := a.receiveCommandDigest(request)
	if err != nil {
		return errors.New("invalid receive payload")
	}
	if previous, seen := a.receiveCommandReceipts.lookup(request.ID); seen {
		if previous.digest != digest {
			return requestError{code: "request_id_conflict", err: errors.New("request ID already belongs to another receive command")}
		}
		a.deps.log("host.receive_command_replayed", map[string]any{
			"command": request.Command, "request_id": request.ID,
			"operation_id": request.OperationID, "accepted": previous.rejection == nil,
		})
		return previous.rejection
	}
	err = admit(request)
	a.receiveCommandReceipts.record(request.ID, receiveCommandReceipt{digest: digest, rejection: err})
	return err
}
