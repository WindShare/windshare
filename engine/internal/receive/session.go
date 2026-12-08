package receive

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/windshare/windshare/connectivity/nativepeer"
	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/connectivity/v2peer/peerset"
	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/downloadmetrics"
	"github.com/windshare/windshare/core/link"
	"github.com/windshare/windshare/core/session"
	"github.com/windshare/windshare/core/session/receivercontinuation"
	receiversession "github.com/windshare/windshare/core/session/receiversession"
	transferlanes "github.com/windshare/windshare/core/transfer/lanes"
	"github.com/windshare/windshare/engine/internal/receive/browsecache"
	"github.com/windshare/windshare/engine/internal/task"
)

const (
	maxBrowseCacheDirs    = browsecache.DefaultMaxDirs
	maxBrowseCacheBytes   = browsecache.DefaultMaxBytes
	maxBrowseCursors      = browsecache.DefaultMaxCursors
	scanProgressMinPeriod = 100 * time.Millisecond
)

var (
	ErrSessionClosed      = errors.New("receive session is closed")
	ErrSessionUnavailable = errors.New("receive session is unavailable")
)

type SessionState uint8

const (
	SessionConnecting SessionState = iota
	SessionConnected
	SessionReconnecting
	SessionStopped
	SessionFailed
	SessionClosed
)

type CatalogScanProgress struct {
	DirectoryID       catalog.DirectoryID
	DiscoveredEntries uint64
}

type SessionSnapshot struct {
	State         SessionState
	ShareInstance catalog.ShareInstance
	SyntheticRoot catalog.DirectoryID
	Connectivity  ConnectivityPolicy
	ContentPath   ContentPath
	ScanProgress  *CatalogScanProgress
	ShareStopped  bool
	Err           error
}

type DirectoryPage struct {
	DirectoryID  catalog.DirectoryID
	Generation   catalog.DirectoryGeneration
	PageIndex    uint32
	PageCount    uint32
	OmittedCount uint64
	Entries      []catalog.Entry
}

func (p DirectoryPage) HasMore() bool {
	return p.PageCount > 0 && p.PageIndex < p.PageCount-1
}

type SessionRequest struct {
	Capability   link.Link
	Connectivity ConnectivityPolicy
	WaitTimeout  time.Duration
	Diagnostics  diagnostics.Sink
}

type SessionResult struct {
	ShareStopped bool
	Connectivity downloadmetrics.Snapshot
}

// Session owns a joined share connection for progressive directory browsing and
// optional zero-rehandshake download attachment across protocol generations.
type Session struct {
	request      SessionRequest
	connectivity receiverConnectivityPlan
	deps         Dependencies
	runner       *runner

	ready    chan struct{}
	lifetime context.Context
	cancel   context.CancelFunc
	attached sync.WaitGroup
	browse   *browsecache.Store

	mu               sync.Mutex
	state            SessionState
	shareInstance    catalog.ShareInstance
	syntheticRoot    catalog.DirectoryID
	contentPath      ContentPath
	activeBrowses    map[catalog.DirectoryID]int
	scanProgress     *CatalogScanProgress
	lastScanNotify   time.Time
	shareStopped     bool
	err              error
	notify           func()
	closing          bool
	readyClosed      bool
	contentLeases    int
	contentReady     chan struct{}
	contentReadyOpen bool
	paths            *receiverContentPaths
	metrics          *downloadmetrics.Metrics
	observation      getObservation
	options          receiverPeerOptions
	continuation     *receivercontinuation.Session
	activeSession    *getReceiverSession
	activeExecution  *getTransferExecution
	replacementErr   error
	attachedTrackers map[*ContentLease]*Tracker
}

func NewSession(request SessionRequest, deps Dependencies) (*Session, error) {
	if request.Capability.Suite != link.SuiteSenderAuthenticated || request.WaitTimeout < 0 {
		return nil, errInvalidRequest
	}
	plan, err := request.Connectivity.receiverPlan()
	if err != nil {
		return nil, err
	}
	deps = deps.normalized()
	lifetime, cancel := context.WithCancel(context.Background())
	return &Session{
		request:          request,
		connectivity:     plan,
		deps:             deps,
		ready:            make(chan struct{}),
		lifetime:         lifetime,
		cancel:           cancel,
		state:            SessionConnecting,
		contentReady:     make(chan struct{}),
		attachedTrackers: make(map[*ContentLease]*Tracker),
		activeBrowses:    make(map[catalog.DirectoryID]int),
		browse:           browsecache.NewStore(maxBrowseCacheDirs, maxBrowseCacheBytes, maxBrowseCursors),
	}, nil
}

func (s *Session) Run(ctx context.Context, control task.Control) task.Completion[SessionResult] {
	s.deps.Control = control
	s.deps.Control.Diagnostics = control.Diagnostics
	s.mu.Lock()
	s.notify = control.StateChanged
	s.mu.Unlock()

	stopLifetime := context.AfterFunc(ctx, s.cancel)
	defer stopLifetime()
	defer s.cancel()

	a, metrics, observation, paths := s.initRuntime(control)
	startedAt := a.clock.Now()
	prepared := preparedRequest{
		link:         s.request.Capability,
		connectivity: s.connectivity,
		waitTimeout:  s.request.WaitTimeout,
	}

	defer func() { _ = s.teardown() }()

	initial, step := a.connectGetReceiverWithProgress(
		s.lifetime,
		prepared,
		false,
		observation,
		receiversession.CatalogScanProgressObserverFunc(s.observeCatalogScanProgress),
	)
	if step != stepReady {
		return s.failPreparation(ctx.Err(), step, observation, metrics)
	}

	if completion, failed := s.activateInitialSession(ctx, control, a, prepared, initial, startedAt, metrics, observation, paths); failed {
		return completion
	}

	terminalErr, stopped := s.monitorGenerations(s.lifetime)
	ctxErr := ctx.Err()
	closeErr := s.teardownWithState(ctxErr, terminalErr, stopped)
	if closeErr != nil && terminalErr == nil {
		s.finishState(ctxErr, closeErr, stopped)
	}
	outcome, class := s.classifySessionOutcome(ctxErr, terminalErr, stopped, closeErr)
	return s.sessionCompletion(ctxErr, outcome, class, terminalErr, closeErr, metrics.Snapshot(true))
}

func (s *Session) initRuntime(control task.Control) (*runner, *downloadmetrics.Metrics, getObservation, *receiverContentPaths) {
	a := &runner{
		receiverRecoveryOptions: s.deps.Recovery,
		receiverPeerFactory:     s.deps.PeerFactory,
		receiverDial:            s.deps.ReceiverDial,
		control:                 control,
		clock:                   s.deps.Clock,
		receiveCapacity:         s.deps.Capacity,
		connectivityCapacity:    s.deps.Connectivity,
		resolveEndpoints:        s.deps.ResolveEndpoints,
	}
	s.runner = a
	metrics := downloadmetrics.Prepare(a.clock.Now)
	observation := newObservation(control, control.Diagnostics.Enabled(), metrics)
	paths := newReceiverContentPaths(observation)
	s.mu.Lock()
	s.metrics = metrics
	s.observation = observation
	s.paths = paths
	s.mu.Unlock()
	return a, metrics, observation, paths
}

func (s *Session) failPreparation(ctxErr error, step stepOutcome, observation getObservation, metrics *downloadmetrics.Metrics) task.Completion[SessionResult] {
	failure := observation.failureSnapshot()
	pre := settlePreparationFailure(step, failure, ctxErr, nil)
	shareStopped := pre.Value.Recovery.ShareStopped()
	closeErr := s.teardownWithState(ctxErr, pre.Err, shareStopped)
	primaryErr, class := pre.Err, pre.FailureClass
	if closeErr != nil {
		// Pure caller cancellation is not a primary business failure; when
		// teardown also fails, surface it solely through CleanupError/CleanupClass.
		if !shareStopped && isZeroOrCancellationPreparationFailure(failure, ctxErr) {
			primaryErr = nil
			class = task.FailureLocal
		}
		if primaryErr == nil {
			s.finishState(ctxErr, closeErr, shareStopped)
		}
	}
	return s.sessionCompletion(ctxErr, pre.Outcome, class, primaryErr, closeErr, metrics.Snapshot(true))
}

func (s *Session) activateInitialSession(
	ctx context.Context,
	control task.Control,
	a *runner,
	prepared preparedRequest,
	initial *getReceiverSession,
	startedAt time.Time,
	metrics *downloadmetrics.Metrics,
	observation getObservation,
	paths *receiverContentPaths,
) (task.Completion[SessionResult], bool) {
	observation.emit(GenerationChanged{Current: initial.runtime.ProtocolSessionID()})
	nativeConfig := nativepeer.Config{Side: nativepeer.SideReceiver, Now: a.clock.Now, Pool: s.deps.ICEPool}
	if control.Diagnostics.Enabled() {
		nativeConfig.ObservationCapacity = nativepeer.DefaultObservationCapacity
	}
	native, err := s.deps.Connectivity.NewNative(nativeConfig)
	if err != nil {
		initial.Close()
		ctxErr := ctx.Err()
		closeErr := s.teardownWithState(ctxErr, err, false)
		return s.sessionCompletion(ctxErr, task.OutcomeFailed, task.FailureLocal, err, closeErr, metrics.Snapshot(true)), true
	}
	options := receiverPeerOptions{budget: peerset.NewBudget(startedAt), native: native}
	observation.registerNative(native)
	initial.runtime.BindDownloadMetrics(metrics)

	s.mu.Lock()
	s.options = options
	s.activeSession = initial
	contentGate := s.contentReady
	s.mu.Unlock()

	outputPrep := getOutputPreparation{contentReady: contentGate, paths: paths}
	execution, step := a.prepareGetConnectivity(s.lifetime, prepared, outputPrep, initial.runtime, observation, options)
	if step != stepReady {
		return s.failPreparation(ctx.Err(), step, observation, metrics), true
	}
	continuation, err := receivercontinuation.New(s.lifetime, initial.runtime, s.replace)
	if err != nil {
		execution.Close()
		ctxErr := ctx.Err()
		closeErr := s.teardownWithState(ctxErr, err, false)
		return s.sessionCompletion(ctxErr, task.OutcomeFailed, task.FailureLocal, err, closeErr, metrics.Snapshot(true)), true
	}
	continuation.BindDownloadMetrics(metrics)
	if rootPage, ok := initial.runtime.PreloadedRootPage(); ok {
		s.browse.SeedPage(rootPage)
	}

	descriptor := initial.runtime.Descriptor()
	s.mu.Lock()
	s.activeExecution = execution
	s.continuation = continuation
	s.shareInstance = descriptor.ShareInstance()
	s.syntheticRoot = descriptor.SyntheticRoot()
	s.state = SessionConnected
	s.signalReadyLocked()
	notify := s.notify
	s.mu.Unlock()
	if notify != nil {
		notify()
	}
	return task.Completion[SessionResult]{}, false
}

func (s *Session) monitorGenerations(ctx context.Context) (error, bool) {
	for {
		s.mu.Lock()
		current := s.activeSession
		cont := s.continuation
		s.mu.Unlock()
		if current == nil || current.runtime == nil {
			return ErrSessionClosed, false
		}
		select {
		case <-ctx.Done():
			return nil, false
		case <-current.runtime.Done():
		}
		if ctx.Err() != nil {
			return nil, false
		}
		peerStop, relayStop := s.shareStopErrorsFor(current)
		if peerStop != nil || relayStop != nil {
			return errors.Join(peerStop, relayStop), true
		}
		if !current.runtime.PathsExhausted() {
			err := current.runtime.Err()
			if err == nil {
				err = session.ErrRuntimeClosed
			}
			return err, session.PeerStopped(err)
		}
		s.setState(SessionReconnecting)
		// WaitSessionChange drives continuation recovery when no browse or transfer
		// RPC is currently in flight, so the UI reflects reconnecting -> online live.
		if _, err := cont.WaitSessionChange(ctx, current.runtime.ProtocolSessionID()); err != nil {
			if ctx.Err() != nil {
				return nil, false
			}
			peerStop, relayStop = s.shareStopErrors()
			if peerStop != nil || relayStop != nil || session.PeerStopped(err) || errors.Is(err, relayset.ErrReceiverShareStopped) {
				return errors.Join(err, peerStop, relayStop), true
			}
			return err, false
		}
		s.setState(SessionConnected)
	}
}

func (s *Session) replace(ctx context.Context, _ *receiversession.Runtime) (*receiversession.Runtime, error) {
	s.mu.Lock()
	if s.closing || s.activeSession == nil {
		s.mu.Unlock()
		return nil, replacementStopError(ctx)
	}
	oldSession := s.activeSession
	oldExecution := s.activeExecution
	options := s.options
	s.mu.Unlock()

	s.setState(SessionReconnecting)
	s.setAttachedPhase(PhaseReconnecting)

	if oldExecution != nil {
		oldExecution.CloseWithReason(ReceiverLocalStopRuntimeSessionFailure)
	}
	if err := s.closeReplacedSession(oldSession, options.native); err != nil {
		return nil, err
	}
	s.observation.completeGeneration()

	next, err := oldSession.recovery.replace(ctx)
	if err != nil {
		if ctx.Err() == nil {
			s.recordReplacementError(err)
		}
		return nil, err
	}
	next.runtime.BindDownloadMetrics(s.metrics)

	s.mu.Lock()
	if s.closing || ctx.Err() != nil {
		s.mu.Unlock()
		next.Close()
		return nil, replacementStopError(ctx)
	}
	if s.contentLeases > 0 {
		s.openContentGateLocked()
	} else if s.contentReadyOpen {
		// No download or preview is attached on the fresh generation: re-arm the
		// gate so relay content stays suspended until another lease activates.
		s.contentReady = make(chan struct{})
		s.contentReadyOpen = false
	}
	contentGate := s.contentReady
	paths := s.paths
	s.mu.Unlock()

	prepared := preparedRequest{
		link:         s.request.Capability,
		connectivity: s.connectivity,
		waitTimeout:  s.request.WaitTimeout,
	}
	outputPrep := getOutputPreparation{contentReady: contentGate, paths: paths}
	nextExecution, step := s.runner.prepareGetConnectivity(ctx, prepared, outputPrep, next.runtime, s.observation, options)
	if step != stepReady {
		next.Close()
		cause := replacementAdmissionCause(s.observation.failureSnapshot())
		if ctx.Err() == nil {
			s.recordReplacementError(cause)
		}
		return nil, errors.Join(errors.New("replacement content admission failed"), cause)
	}
	nextExecution.paths.resetGeneration()

	s.mu.Lock()
	if s.closing || ctx.Err() != nil {
		s.mu.Unlock()
		nextExecution.Close()
		next.Close()
		return nil, replacementStopError(ctx)
	}
	s.activeSession = next
	s.activeExecution = nextExecution
	s.state = SessionConnected
	// Reconcile the content gate and peer demand against live leases under s.mu
	// so AcquireContent/Release calls that raced prepareGetConnectivity on the
	// closed old execution cannot leave the fresh generation stranded.
	s.syncContentDemandLocked()
	notify := s.notify
	s.mu.Unlock()
	if notify != nil {
		notify()
	}
	s.setAttachedPhase(PhaseRunning)

	s.observation.emit(GenerationChanged{
		Previous: oldSession.runtime.ProtocolSessionID(),
		Current:  next.runtime.ProtocolSessionID(),
	})
	return next.runtime, nil
}

func (s *Session) closeReplacedSession(oldSession *getReceiverSession, native *nativepeer.NativePeerConnectivity) error {
	if oldSession == nil {
		return nil
	}
	oldSession.Close()
	if oldSession.runtime == nil {
		return nil
	}
	if err := oldSession.runtime.CleanupError(); err != nil {
		s.observation.recordCleanup(err)
		return err
	}
	if native != nil {
		native.CloseSession([16]byte(oldSession.runtime.ProtocolSessionID()))
	}
	return nil
}

func (s *Session) teardown() error {
	return s.teardownWithState(nil, nil, false)
}

func (s *Session) teardownWithState(ctxErr, terminalErr error, stopped bool) error {
	s.mu.Lock()
	if s.closing {
		s.mu.Unlock()
		return nil
	}
	s.closing = true
	// Latch terminal state under s.mu before closing s.ready and canceling
	// s.lifetime so concurrent beginOperation callers observe ShareStopped or
	// the real failure instead of a transient ErrSessionClosed.
	s.latchTerminalLocked(ctxErr, terminalErr, stopped)
	s.signalReadyLocked()
	cont := s.continuation
	notify := s.notify
	s.mu.Unlock()

	s.cancel()
	if notify != nil {
		notify()
	}
	if cont != nil {
		cont.Close()
	}
	// Close browse state before draining attached calls so idle cursors cancel
	// immediately and finishing calls cannot repopulate cached pages or cursors.
	s.browse.Close()
	// Wait for every attached browse call and transfer job to observe lifetime
	// cancellation and finish before releasing transport/native authority.
	s.attached.Wait()

	s.mu.Lock()
	activeSession := s.activeSession
	activeExecution := s.activeExecution
	native := s.options.native
	obs := s.observation
	s.activeSession = nil
	s.activeExecution = nil
	s.continuation = nil
	s.options.native = nil
	s.mu.Unlock()

	activeExecution.Close()
	activeSession.Close()
	var cleanupErr error
	if obs.observationState != nil {
		cleanupErr = obs.cleanupFailure()
	}
	if activeSession != nil && activeSession.runtime != nil {
		cleanupErr = errors.Join(cleanupErr, activeSession.runtime.CleanupError())
	}
	if native != nil && s.runner != nil {
		cleanupCtx, cancel := s.runner.control.CleanupContext()
		cleanupErr = errors.Join(cleanupErr, native.Close(cleanupCtx))
		cancel()
	}
	if obs.observationState != nil {
		obs.complete()
	}
	return cleanupErr
}

func (s *Session) Snapshot() SessionSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	var scan *CatalogScanProgress
	if s.scanProgress != nil {
		copyVal := *s.scanProgress
		scan = &copyVal
	}
	return SessionSnapshot{
		State:         s.state,
		ShareInstance: s.shareInstance,
		SyntheticRoot: s.syntheticRoot,
		Connectivity:  s.request.Connectivity,
		ContentPath:   s.contentPath,
		ScanProgress:  scan,
		ShareStopped:  s.shareStopped,
		Err:           s.err,
	}
}

func replacementStopError(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return ErrSessionClosed
}

func (s *Session) signalReadyLocked() {
	if !s.readyClosed {
		close(s.ready)
		s.readyClosed = true
	}
}

func (s *Session) setState(next SessionState) {
	s.mu.Lock()
	if s.closing || s.state == next {
		s.mu.Unlock()
		return
	}
	s.state = next
	notify := s.notify
	s.mu.Unlock()
	if notify != nil {
		notify()
	}
}

func (s *Session) setContentPath(path ContentPath) {
	s.mu.Lock()
	if s.contentPath == path {
		s.mu.Unlock()
		return
	}
	s.contentPath = path
	notify := s.notify
	s.mu.Unlock()
	if notify != nil {
		notify()
	}
}

func (s *Session) finishState(ctxErr, err error, stopped bool) {
	s.mu.Lock()
	s.latchTerminalLocked(ctxErr, err, stopped)
	s.signalReadyLocked()
	notify := s.notify
	s.mu.Unlock()
	if notify != nil {
		notify()
	}
}

func (s *Session) latchTerminalLocked(ctxErr, err error, stopped bool) {
	clear(s.activeBrowses)
	s.scanProgress = nil
	switch {
	case stopped:
		s.state = SessionStopped
		s.shareStopped = true
		s.err = err
	case ctxErr != nil:
		s.state = SessionClosed
		s.err = nil
	case err != nil:
		s.state = SessionFailed
		s.err = err
	default:
		s.state = SessionClosed
		s.err = nil
	}
}

func (s *Session) recordReplacementError(err error) {
	if err == nil {
		return
	}
	s.mu.Lock()
	s.replacementErr = err
	s.mu.Unlock()
}

func (s *Session) shareStopErrors() (peerStop, relayStop error) {
	s.mu.Lock()
	active := s.activeSession
	s.mu.Unlock()
	return s.shareStopErrorsFor(active)
}

func (s *Session) shareStopErrorsFor(active *getReceiverSession) (peerStop, relayStop error) {
	if active == nil {
		return nil, nil
	}
	if active.runtime != nil {
		if err := active.runtime.Err(); session.PeerStopped(err) {
			peerStop = err
		}
	}
	if active.relays != nil && active.relays.AllRelaysStopped() {
		relayStop = relayset.ErrReceiverShareStopped
	}
	return peerStop, relayStop
}

func (s *Session) classifySessionOutcome(ctxErr, err error, stopped bool, closeErr error) (task.Outcome, task.FailureClass) {
	if stopped {
		return task.OutcomeFailed, task.FailureNetwork
	}
	if err != nil {
		return task.OutcomeFailed, task.FailureNetwork
	}
	if closeErr != nil {
		return task.OutcomeFailed, task.FailureLocal
	}
	if ctxErr != nil {
		return task.OutcomeCancelled, task.FailureNone
	}
	return task.OutcomeStopped, task.FailureNone
}

func (s *Session) sessionCompletion(
	ctxErr error,
	outcome task.Outcome,
	class task.FailureClass,
	err, cleanupErr error,
	connectivity downloadmetrics.Snapshot,
) task.Completion[SessionResult] {
	cleanupClass := localCleanupClass(cleanupErr)
	switch {
	case cleanupErr != nil:
		outcome = task.OutcomeFailed
		if err == nil {
			class = cleanupClass
		} else if class == task.FailureNone {
			class = task.FailureLocal
		}
	case ctxErr != nil && !s.Snapshot().ShareStopped:
		outcome = task.OutcomeCancelled
		class = task.FailureNone
		err = ctxErr
	case outcome == task.OutcomeFailed && err == nil:
		err = ErrSessionUnavailable
	}
	return task.Completion[SessionResult]{
		Settlement: task.Settlement{
			Outcome:      outcome,
			FailureClass: class,
			Err:          err,
			CleanupError: cleanupErr,
			CleanupClass: cleanupClass,
		},
		Value: SessionResult{
			ShareStopped: s.Snapshot().ShareStopped,
			Connectivity: connectivity,
		},
	}
}

func activePathFromActivity(activity []transferlanes.ContentActivity, now time.Time) ContentPath {
	var direct, relay bool
	for _, entry := range activity {
		active := entry.AdmittedLanes > 0 && entry.UsefulBytes > 0 &&
			!entry.LastUsefulAt.IsZero() && now.Sub(entry.LastUsefulAt) <= receiverContentActivityWindow
		if !active {
			continue
		}
		switch entry.Route {
		case transferlanes.RouteDirect:
			direct = true
		case transferlanes.RouteRelay, transferlanes.RouteTURN:
			relay = true
		}
	}
	switch {
	case direct && relay:
		return ContentPathDirectAndRelay
	case direct:
		return ContentPathDirect
	case relay:
		return ContentPathRelay
	default:
		return 0
	}
}
