package relayset

import (
	"bytes"
	"context"
	"errors"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/framechannel"
	"github.com/windshare/windshare/core/liveshare"
	"github.com/windshare/windshare/core/session"
	receiversession "github.com/windshare/windshare/core/session/receiversession"
	v2 "github.com/windshare/windshare/relay/protocol/v2"
	"github.com/windshare/windshare/transport/relayv2"
)

const (
	ReceiverInitialWait        = 10 * time.Second
	receiverFastRecoveryWindow = 55 * time.Second
	receiverMaximumFastDelay   = 5 * time.Second
	receiverSlowRetryDelay     = 30 * time.Second
	receiverMaximumRetryDelay  = time.Minute
)

var (
	ErrReceiverUnavailable  = errors.New("share is temporarily unavailable")
	ErrReceiverWaitExpired  = errors.New("receiver connection waiting deadline expired")
	ErrReceiverShareChanged = errors.New("receiver authenticated share descriptor changed")
	ErrReceiverShareStopped = errors.New("all relay routes for the share are stopped")
	// ErrReceiverDescriptorAuthentication reports that every resolved relay route
	// rejected an unproven initial join at descriptor AEAD authentication. Once
	// any descriptor has authenticated, subsequent failures remain per-endpoint
	// ErrReceiverAuthentication errors.
	ErrReceiverDescriptorAuthentication = errors.New("all relay routes failed initial descriptor authentication")
)

type ReceiverRecoveryPhase string

const (
	ReceiverRecoveryConnecting ReceiverRecoveryPhase = "connecting"
	ReceiverRecoveryRetrying   ReceiverRecoveryPhase = "retrying"
	ReceiverRecoveryWaiting    ReceiverRecoveryPhase = "waiting"
	ReceiverRecoveryConnected  ReceiverRecoveryPhase = "connected"
	ReceiverRecoverySuperseded ReceiverRecoveryPhase = "superseded"
	ReceiverRecoveryTerminal   ReceiverRecoveryPhase = "terminal"
)

// A joined share keeps endpoint decisions and retry pressure across protocol
// generations. Neither a new session nor a lane attachment resets this owner.
type ReceiverRecoveryOptions struct {
	Cooldowns      ReceiverCooldowns
	Diagnostics    diagnostics.Sink
	Clock          Clock
	TimeoutContext func(context.Context, time.Duration) (context.Context, context.CancelFunc)
	InitialWait    time.Duration
	FastWindow     time.Duration
	WaitTimeout    time.Duration
	Jitter         func(time.Duration) time.Duration
	Observe        func(ReceiverRecoveryObservation)
}

type ReceiverRecoveryObservation struct {
	Endpoint             string
	Attempt              uint32
	Phase                ReceiverRecoveryPhase
	Delay                time.Duration
	ProtocolSessionID    [16]byte
	Reconnecting         bool
	ConnectionGeneration uint64
	Recovered            bool
	Err                  error
}

type ReceiverRecovery struct {
	options       ReceiverRecoveryOptions
	mu            sync.Mutex
	routes        map[string]*endpointRecovery
	nextWaveID    uint64
	connectedWave uint64
	descriptor    []byte
	terminal      error
}

type endpointRecovery struct {
	recheckedIn uint64
	attempts    uint32
	generation  uint64
	failed      bool
	refusal     error
	stop        *receiverStopReport
	backoff     endpointBackoff
}

// An unused route waiting for proxy repair is a fallback. An admitted
// route with the same problem keeps its ordinary lane recovery policy.
func (route *endpointRecovery) standby() bool {
	return route.generation == 0 && proxyProblem(route.backoff.cause).waitingForRepair()
}

type endpointBackoff struct {
	until time.Time
	cause error
}

func NewReceiverRecovery(options ReceiverRecoveryOptions) (*ReceiverRecovery, error) {
	if options.InitialWait < 0 || options.FastWindow < 0 || options.WaitTimeout < 0 {
		return nil, errors.New("receiver recovery durations must not be negative")
	}
	if options.Clock == nil {
		options.Clock = SystemClock{}
	}
	if options.TimeoutContext == nil {
		options.TimeoutContext = context.WithTimeout
	}
	if options.InitialWait == 0 {
		options.InitialWait = ReceiverInitialWait
	}
	if options.FastWindow == 0 {
		options.FastWindow = receiverFastRecoveryWindow
	}
	if options.Jitter == nil {
		options.Jitter = func(delay time.Duration) time.Duration {
			const spread = 5
			return delay - delay/spread + time.Duration(rand.Int64N(int64(2*delay/spread)+1))
		}
	}
	routes := options.Cooldowns.initialRoutes(options.Clock)
	options.Cooldowns = ReceiverCooldowns{}
	return &ReceiverRecovery{options: options, routes: routes}, nil
}

type receiverOpenMode uint8

const (
	initialJoin receiverOpenMode = iota
	resumedJoin
	replaceGeneration
)

type receiverOpenSpec struct {
	window time.Duration
	mode   receiverOpenMode
}

func (mode receiverOpenMode) expiry() error {
	if mode == replaceGeneration {
		return ErrReceiverWaitExpired
	}
	return ErrReceiverUnavailable
}

// Join has a finite default window. An explicit caller wait limit also selects
// how long the caller wants to wait before any usable share has been observed.
func (recovery *ReceiverRecovery) Join(ctx context.Context, config ReceiverConfig) (*Receiver, error) {
	return recovery.open(ctx, config, receiverOpenSpec{
		window: recovery.joinWindow(),
		mode:   initialJoin,
	})
}

// Rejoin opens a fresh session for a capability that already authenticated in an
// earlier attempt (for example, after an interactive pause retry). It keeps
// Join's finite wait window and expiry, while never blaming the capability when
// relay descriptors later fail AEAD authentication.
func (recovery *ReceiverRecovery) Rejoin(ctx context.Context, config ReceiverConfig) (*Receiver, error) {
	return recovery.open(ctx, config, receiverOpenSpec{
		window: recovery.joinWindow(),
		mode:   resumedJoin,
	})
}

func (recovery *ReceiverRecovery) joinWindow() time.Duration {
	if recovery.options.WaitTimeout > 0 {
		return recovery.options.WaitTimeout
	}
	return recovery.options.InitialWait
}

// Replace waits through temporary outages until success, terminal rejection, or
// caller cancellation. The unchanged continuation owns the transfer and output.
// Replacement sessions belong to an already-bootstrapped receiver and always
// omit handshake root preload (overriding any valid
// config.Receiver.RootPreloadPolicy) to avoid resending the synthetic root and
// keep reconnects minimal.
func (recovery *ReceiverRecovery) Replace(ctx context.Context, config ReceiverConfig) (*Receiver, error) {
	return recovery.open(ctx, config, receiverOpenSpec{
		window: recovery.options.WaitTimeout,
		mode:   replaceGeneration,
	})
}

func (recovery *ReceiverRecovery) open(ctx context.Context, config ReceiverConfig, spec receiverOpenSpec) (*Receiver, error) {
	config, err := recovery.prepareOpenConfig(ctx, config, spec)
	if err != nil {
		return nil, err
	}
	started := recovery.options.Clock.Now()
	waitCtx, cancel := recovery.joinWaitContext(ctx, spec.window)
	defer cancel()
	candidates, err := config.candidates()
	if err != nil {
		return nil, err
	}
	window := &joinWindow{started: started, mode: spec.mode}
	if spec.window > 0 {
		window.deadline = started.Add(spec.window)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if waitCtx.Err() != nil || window.expired(config.Clock.Now()) {
		return nil, spec.mode.expiry()
	}
	// Only the wait is bounded. A published session inherits the caller's lifetime.
	set, err := newReceiver(ctx, config, candidates, window)
	if err != nil {
		if spec.mode == initialJoin && candidates.pending == nil && recovery.allRelaysFailedDescriptorAuth(candidates.endpoints) {
			return nil, errors.Join(ErrReceiverDescriptorAuthentication, err)
		}
		return nil, err
	}
	if _, _, err = set.WaitReady(waitCtx); err != nil {
		return nil, set.joinFailure(ctx, waitCtx, err, spec.mode == initialJoin)
	}
	set.traceSelection(false)
	return set, nil
}

func (recovery *ReceiverRecovery) prepareOpenConfig(
	ctx context.Context,
	config ReceiverConfig,
	spec receiverOpenSpec,
) (ReceiverConfig, error) {
	if ctx == nil {
		return ReceiverConfig{}, errors.New("receiver recovery requires caller lifetime")
	}
	if err := ctx.Err(); err != nil {
		return ReceiverConfig{}, err
	}
	if err := validateReceiverCandidates(config); err != nil {
		return ReceiverConfig{}, err
	}
	if !config.Receiver.RootPreloadPolicy.Valid() {
		return ReceiverConfig{}, session.ErrRuntimeConfig
	}
	if spec.mode == replaceGeneration {
		config.Receiver.RootPreloadPolicy = receiversession.RootPreloadOmit
	} else {
		// A caller opening a new join window can retry an expired receipt.
		// Automatic waves within the window keep their per-route suppression.
		recovery.mu.Lock()
		recovery.clearStopReportsLocked("stop_cleared_on_join")
		recovery.mu.Unlock()
	}
	config.recovery = recovery
	config.Clock = recovery.options.Clock
	return config, nil
}

func isShareWideJoinTerminal(err error) bool {
	return session.PeerStopped(err) || errors.Is(err, ErrReceiverShareChanged) ||
		errors.Is(err, ErrReceiverShareStopped) || errors.Is(err, ErrReceiverDescriptorAuthentication)
}

func (recovery *ReceiverRecovery) joinWaitContext(ctx context.Context, window time.Duration) (context.Context, context.CancelFunc) {
	if window > 0 {
		return recovery.options.TimeoutContext(ctx, window)
	}
	return context.WithCancel(ctx)
}

func (recovery *ReceiverRecovery) routeLocked(endpoint string) *endpointRecovery {
	route := recovery.routes[endpoint]
	if route == nil {
		route = &endpointRecovery{}
		recovery.routes[endpoint] = route
	}
	return route
}

func (recovery *ReceiverRecovery) endpoints(endpoints []string) ([]string, error) {
	recovery.mu.Lock()
	defer recovery.mu.Unlock()
	return recovery.endpointsLocked(endpoints)
}

func (recovery *ReceiverRecovery) endpointsLocked(endpoints []string) ([]string, error) {
	if recovery.terminal != nil {
		return nil, recovery.terminal
	}
	eligible := make([]string, 0, len(endpoints))
	var rejected []error
	now := recovery.options.Clock.Now()
	for _, endpoint := range endpoints {
		if err := recovery.rejectionLocked(endpoint, now); err != nil {
			rejected = append(rejected, err)
		} else {
			eligible = append(eligible, endpoint)
		}
	}
	if len(eligible) == 0 {
		return nil, &ReceiverJoinFailure{causes: rejected}
	}
	return eligible, nil
}

func (recovery *ReceiverRecovery) allRelaysFailedDescriptorAuth(candidates []string) bool {
	recovery.mu.Lock()
	defer recovery.mu.Unlock()
	// Once any descriptor authenticated under this capability, later AEAD
	// failures prove relay corruption or drift rather than an invalid key.
	if len(candidates) == 0 || recovery.descriptor != nil || recovery.terminal != nil {
		return false
	}
	for _, endpoint := range candidates {
		route := recovery.routes[endpoint]
		if route == nil || !errors.Is(route.refusal, liveshare.ErrDescriptorAuthentication) {
			return false
		}
	}
	return true
}

func (recovery *ReceiverRecovery) validateDescriptor(object []byte) error {
	recovery.mu.Lock()
	defer recovery.mu.Unlock()
	if recovery.terminal != nil {
		return recovery.terminal
	}
	if recovery.descriptor == nil {
		recovery.descriptor = append([]byte(nil), object...)
		return nil
	}
	if !bytes.Equal(recovery.descriptor, object) {
		recovery.terminal = ErrReceiverShareChanged
		return recovery.terminal
	}
	return nil
}

func (recovery *ReceiverRecovery) recordFailure(endpoint string, err error) {
	// A retired lane can influence routing but never confirm a fresh join.
	recovery.recordDialFailure(endpoint, err, 0)
}

func (recovery *ReceiverRecovery) recordDialFailure(endpoint string, err error, waveID uint64) {
	if err == nil || session.PeerStopped(err) {
		return
	}
	retryable := receiverEndpointRetryable(err)
	var backoff endpointBackoff
	var delay time.Duration
	if retryable {
		backoff, delay = recovery.failureBackoff(err)
	}
	recovery.mu.Lock()
	defer recovery.mu.Unlock()
	route := recovery.routeLocked(endpoint)
	route.failed = true
	if !retryable {
		if rejection, ok := errors.AsType[*relayv2.RelayError](err); ok && rejection != nil && rejection.Code == v2.ErrorStopped {
			recovery.cacheStopLocked(endpoint, err, waveID)
		} else {
			route.refusal = err
		}
		return
	}
	if !backoff.until.Before(route.backoff.until) {
		if delay > 0 && backoff.until.After(route.backoff.until) {
			recovery.traceCooldownLocked(endpoint, delay, backoff.cause)
		}
		route.backoff = backoff
	}
}

// Sample congestion backoff once per real failure. A sibling waking the race
// must neither redial this route early nor renew its wait. Server deadlines
// remain a floor independent of local jitter.
func (recovery *ReceiverRecovery) failureBackoff(err error) (endpointBackoff, time.Duration) {
	delay := min(relayv2.RetryAfter(err), receiverMaximumRetryDelay)
	if pressure, ok := errors.AsType[*framechannel.BandwidthWaitError](err); ok {
		delay = max(delay, recovery.jitteredDelay(max(receiverSlowRetryDelay, pressure.RetryAfter)))
		// The recovery owner outlives the retired channel held by Pressure.
		err = &framechannel.BandwidthWaitError{Cause: pressure.Cause, RetryAfter: pressure.RetryAfter}
	}
	return endpointBackoff{until: recovery.options.Clock.Now().Add(delay), cause: err}, delay
}

type receiverDial struct {
	attempt uint32
	standby error
}

func (recovery *ReceiverRecovery) begin(endpoint string) (receiverDial, error) {
	recovery.mu.Lock()
	defer recovery.mu.Unlock()
	if recovery.terminal != nil {
		return receiverDial{}, recovery.terminal
	}
	rejection := recovery.rejectionLocked(endpoint, recovery.options.Clock.Now())
	route := recovery.routes[endpoint]
	dial := receiverDial{attempt: route.attempts}
	if rejection != nil {
		return dial, rejection
	}
	if route.backoff.cause != nil {
		if route.backoff.until.After(recovery.options.Clock.Now()) {
			return dial, route.backoff.cause
		}
		// An in-flight dial cannot corroborate a sibling's proxy diagnosis.
		// Keep the previous cause with the attempt in case another route wins.
		if route.standby() {
			dial.standby = route.backoff.cause
		}
		route.backoff = endpointBackoff{}
	}
	route.attempts++
	dial.attempt = route.attempts
	return dial, nil
}

type receiverRetryPace struct {
	phase ReceiverRecoveryPhase
	delay time.Duration
}

func (recovery *ReceiverRecovery) scheduleEndpointRetry(endpoint string, pace receiverRetryPace, runtime *receiversession.Runtime) time.Duration {
	recovery.mu.Lock()
	route := recovery.routeLocked(endpoint)
	ordinal, backoff := route.attempts, route.backoff
	inherited := backoff.cause != nil && !route.failed
	recovery.mu.Unlock()

	remaining := backoff.until.Sub(recovery.options.Clock.Now())
	if inherited {
		// An inherited deadline blocked the first dial. There is no new
		// failure to report or local retry interval to apply.
		return max(0, remaining)
	}
	observedCause := backoff.cause
	if proxyProblem(backoff.cause).waitingForRepair() {
		// A user who repaired the proxy can immediately retry. Keep this
		// local wait out of the relay cooldown inherited by new attempts.
		pace.phase = ReceiverRecoveryWaiting
		pace.delay = max(remaining, recovery.jitteredDelay(receiverSlowRetryDelay))
		// A per-route wait may ask the user for a repair only when the
		// same diagnosis also explains the whole session's wait.
		if recovery.ReconnectCause() == nil {
			observedCause = nil
		}
	} else if _, busy := errors.AsType[*framechannel.BandwidthWaitError](backoff.cause); busy {
		pace.phase = ReceiverRecoveryWaiting
		pace.delay = max(0, remaining)
	} else {
		pace.delay = max(pace.delay, remaining)
	}
	recovery.observe(endpoint, ordinal, pace.phase, pace.delay, runtime, observedCause)
	return pace.delay
}

func (recovery *ReceiverRecovery) observe(endpoint string, attempt uint32, phase ReceiverRecoveryPhase, delay time.Duration, runtime *receiversession.Runtime, err error) {
	recovery.mu.Lock()
	route := recovery.routeLocked(endpoint)
	recovered := false
	if phase == ReceiverRecoveryConnected {
		route.generation++
		// Only connections following a prior failure or earlier generation are
		// recoveries; a clean first attach after initial supersession is not.
		recovered = route.generation > 1 || route.failed
		route.failed = false
	}
	generation := route.generation
	// An unused standby can settle the cause of a share-wide reconnect
	// even before it has a connection generation of its own.
	reconnecting := runtime == nil && recovery.connectedWave != 0
	recovery.mu.Unlock()
	if recovery.options.Observe == nil {
		return
	}
	observation := ReceiverRecoveryObservation{Endpoint: endpoint, Attempt: attempt, Phase: phase, Delay: delay,
		Reconnecting: reconnecting, ConnectionGeneration: generation, Recovered: recovered, Err: err}
	if runtime != nil {
		observation.ProtocolSessionID = [16]byte(runtime.ProtocolSessionID())
	}
	recovery.options.Observe(observation)
}

func (recovery *ReceiverRecovery) retryPace(started time.Time, attempt uint32) receiverRetryPace {
	if !recovery.options.Clock.Now().Before(started.Add(recovery.options.FastWindow)) {
		return receiverRetryPace{phase: ReceiverRecoveryWaiting, delay: recovery.jitteredDelay(receiverSlowRetryDelay)}
	}
	delay := min(receiverRetryDelay*time.Duration(uint64(1)<<min(attempt, 5)), receiverMaximumFastDelay)
	return receiverRetryPace{phase: ReceiverRecoveryRetrying, delay: recovery.jitteredDelay(delay)}
}

func (recovery *ReceiverRecovery) jitteredDelay(delay time.Duration) time.Duration {
	delay = min(delay, receiverMaximumRetryDelay)
	// A supplied jitter source cannot introduce an immediate busy loop or
	// bypass the bounded retry interval.
	return min(max(recovery.options.Jitter(delay), delay/2), receiverMaximumRetryDelay)
}
