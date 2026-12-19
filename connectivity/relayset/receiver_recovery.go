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
	disabled    error
	stop        *receiverStopReport
	backoff     endpointBackoff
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
	expiry error
	mode   receiverOpenMode
}

// Join has a finite default window. An explicit caller wait limit also selects
// how long the caller wants to wait before any usable share has been observed.
func (recovery *ReceiverRecovery) Join(ctx context.Context, config ReceiverConfig) (*Receiver, error) {
	return recovery.open(ctx, config, receiverOpenSpec{
		window: recovery.joinWindow(),
		expiry: ErrReceiverUnavailable,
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
		expiry: ErrReceiverUnavailable,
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
		expiry: ErrReceiverWaitExpired,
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
	var last error
	for attempt := uint32(0); ; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if waitCtx.Err() != nil || (spec.window > 0 && !recovery.options.Clock.Now().Before(started.Add(spec.window))) {
			return nil, errors.Join(spec.expiry, last)
		}
		set, err := recovery.joinOnce(ctx, waitCtx, config, &candidates, spec.mode == initialJoin)
		if err == nil {
			return set, nil
		}
		last = err
		if terminalErr := terminalAttemptError(ctx, waitCtx, spec.expiry, err); terminalErr != nil {
			return nil, terminalErr
		}
		if err := recovery.waitForRetryWave(ctx, waitCtx, started, attempt, candidates, spec, last); err != nil {
			return nil, err
		}
		candidates, err = candidates.nextWave(config)
		if err != nil {
			return nil, err
		}
	}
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

func terminalAttemptError(ctx, waitCtx context.Context, expiry, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if isShareWideJoinTerminal(err) {
		return err
	}
	if _, joined := errors.AsType[*ReceiverJoinFailure](err); !joined {
		if waitCtx.Err() != nil {
			return errors.Join(expiry, err)
		}
		return err
	}
	return nil
}

func (recovery *ReceiverRecovery) waitForRetryWave(
	ctx, waitCtx context.Context,
	started time.Time,
	attempt uint32,
	candidates receiverCandidates,
	spec receiverOpenSpec,
	last error,
) error {
	eligible, err := recovery.endpoints(candidates.endpoints)
	if err != nil && (candidates.pending == nil || isShareWideJoinTerminal(err)) {
		return err
	}
	if err != nil && !candidates.canRefresh() {
		return last
	}

	pace := recovery.retryPace(started, attempt)
	delay := recovery.scheduleWave(eligible, pace)
	var wake <-chan struct{}
	if candidates.canRefresh() {
		wake = candidates.pending.Changed
		remaining := candidates.retryAt.Sub(recovery.options.Clock.Now())
		if candidates.retryAt.IsZero() {
			// A resolver without a cooldown still shares the wave's retry budget.
			remaining = pace.delay
		}
		if len(eligible) == 0 {
			delay = remaining
		} else {
			delay = min(delay, remaining)
		}
	}
	if spec.window > 0 {
		delay = min(delay, max(0, started.Add(spec.window).Sub(recovery.options.Clock.Now())))
	}
	if err = recovery.options.Clock.Wait(waitCtx, max(0, delay), wake); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.Join(spec.expiry, last)
	}
	return nil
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

func (recovery *ReceiverRecovery) joinOnce(ctx, waitCtx context.Context, config ReceiverConfig, candidates *receiverCandidates, initial bool) (*Receiver, error) {
	// A successful session borrows the caller lifetime, never the waiting
	// deadline. Failed candidates are joined before another one is created.
	set, err := newReceiver(ctx, config, *candidates)
	if err != nil {
		if initial && candidates.pending == nil &&
			recovery.allRelaysFailedDescriptorAuth(candidates.endpoints) {
			return nil, errors.Join(ErrReceiverDescriptorAuthentication, err)
		}
		return nil, err
	}
	if _, _, err = set.WaitReady(waitCtx); err != nil {
		set.Close()
		// WaitReady can lose to the join deadline while a candidate is
		// delivering an authenticated stop. Close joins every candidate.
		if stop := set.SenderStop(); stop != nil {
			set.traceSelection(true)
			return nil, stop
		}
		stopped := set.AllRelaysStopped()
		set.traceSelection(stopped)
		if stopped {
			return nil, errors.Join(ErrReceiverShareStopped, err)
		}
		if initial && set.allRelaysFailedDescriptorAuth() {
			return nil, errors.Join(ErrReceiverDescriptorAuthentication, err)
		}
		*candidates = set.candidateSnapshot()
		return nil, err
	}
	set.traceSelection(false)
	return set, nil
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
		if route == nil || !errors.Is(route.disabled, liveshare.ErrDescriptorAuthentication) {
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
			route.disabled = err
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

func (recovery *ReceiverRecovery) begin(endpoint string) (uint32, error) {
	recovery.mu.Lock()
	defer recovery.mu.Unlock()
	if recovery.terminal != nil {
		return 0, recovery.terminal
	}
	rejection := recovery.rejectionLocked(endpoint, recovery.options.Clock.Now())
	route := recovery.routes[endpoint]
	if rejection != nil {
		return route.attempts, rejection
	}
	if route.backoff.cause != nil {
		if route.backoff.until.After(recovery.options.Clock.Now()) {
			return route.attempts, route.backoff.cause
		}
		route.backoff = endpointBackoff{}
	}
	route.attempts++
	return route.attempts, nil
}

type receiverRetryPace struct {
	phase ReceiverRecoveryPhase
	delay time.Duration
}

// Ordinary failures share the wave's jittered pace. Endpoint-specific waits
// and observations depend only on that endpoint's own failure.
func (recovery *ReceiverRecovery) scheduleWave(endpoints []string, pace receiverRetryPace) time.Duration {
	earliest := receiverMaximumRetryDelay
	for _, endpoint := range endpoints {
		earliest = min(earliest, recovery.scheduleEndpointRetry(endpoint, pace, nil))
	}
	return earliest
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
	if _, busy := errors.AsType[*framechannel.BandwidthWaitError](backoff.cause); busy {
		pace.phase = ReceiverRecoveryWaiting
		pace.delay = max(0, remaining)
	} else {
		pace.delay = max(pace.delay, remaining)
	}
	recovery.observe(endpoint, ordinal, pace.phase, pace.delay, runtime, backoff.cause)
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
	recovery.mu.Unlock()
	if recovery.options.Observe == nil {
		return
	}
	observation := ReceiverRecoveryObservation{Endpoint: endpoint, Attempt: attempt, Phase: phase, Delay: delay,
		ConnectionGeneration: generation, Recovered: recovered, Err: err}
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
