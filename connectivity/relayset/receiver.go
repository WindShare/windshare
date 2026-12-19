package relayset

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/windshare/windshare/core/framechannel"

	"github.com/windshare/windshare/core/liveshare"
	"github.com/windshare/windshare/core/session/protocolsession"

	"github.com/windshare/windshare/core/session"
	receiversession "github.com/windshare/windshare/core/session/receiversession"
	transferfault "github.com/windshare/windshare/core/transfer/fault"
	transferlanes "github.com/windshare/windshare/core/transfer/lanes"
	v2 "github.com/windshare/windshare/relay/protocol/v2"
	"github.com/windshare/windshare/transport/relayv2"
)

const receiverAttemptTimeout = 10 * time.Second
const receiverRetryDelay = 250 * time.Millisecond

var ErrReceiverAuthentication = errors.New("receiver relay authentication failed")

// ReceiverJoinFailure retains endpoint authority boundaries. A terminal
// response from one endpoint cannot veto recovery through an independently failed relay.
type ReceiverJoinFailure struct {
	causes         []error
	retryEndpoints []string
}

func (failure *ReceiverJoinFailure) Error() string {
	if cause := errors.Join(failure.causes...); cause != nil {
		return cause.Error()
	}
	return "receiver could not join any relay endpoint"
}
func (failure *ReceiverJoinFailure) Unwrap() []error { return append([]error(nil), failure.causes...) }
func (failure *ReceiverJoinFailure) RetryEndpoints() []string {
	return append([]string(nil), failure.retryEndpoints...)
}

// errInitialHandshakeSuperseded reports that another relay published the
// session while this endpoint was racing its initial handshake. The endpoint
// itself is healthy and transitions to demand-driven lane attachment.
var errInitialHandshakeSuperseded = errors.New("initial relay handshake superseded")

// errRelayLaneClosed covers a closed receiver lane whose connection recorded no
// transport or relay-session failure (such as a local Channel.Close() or a test
// stub without Err). Wrapping relayv2.ErrClosed keeps the failure retryable and
// classified as relay_unavailable without claiming the relay sent a
// SettlementNotice (relayv2.ErrSessionRetired).
var errRelayLaneClosed = fmt.Errorf("relay lane closed: %w", relayv2.ErrClosed)

func receiverEndpointRetryable(err error) bool {
	if session.PeerStopped(err) {
		return false
	}
	if boundary, ok := errors.AsType[*transferfault.BoundaryError](err); ok {
		if code, ok := boundary.Fault().SessionCode(); ok && code == transferfault.SessionProtocol {
			return false
		}
	}
	for _, terminal := range []error{ErrReceiverAuthentication, ErrReceiverShareChanged, relayv2.ErrProtocol,
		protocolsession.ErrServerHelloMalformed, protocolsession.ErrServerHelloSignature,
		protocolsession.ErrLaneSignature, protocolsession.ErrEnvelopeAuthentication} {
		if errors.Is(err, terminal) {
			return false
		}
	}
	var rejection *relayv2.RelayError
	if !errors.As(err, &rejection) {
		return true
	}
	switch rejection.Code {
	case v2.ErrorNotFound, v2.ErrorStarting, v2.ErrorAdmission, v2.ErrorAccessUnavailable:
		return true
	default:
		return false
	}
}

type ReceiverConfig struct {
	recovery    *ReceiverRecovery
	Clock       Clock
	Receiver    liveshare.ReceiverConfig
	Dial        func(context.Context, relayv2.ReceiverConfig) (ReceiverConnection, error)
	DialOptions relayv2.DialOptions
	Connected   func(ReceiverConnection)
	Discovery   CandidateDiscovery
}

// Receiver owns relay connections for one cryptographic session. Competing
// initial handshakes race to publish the first usable session; losers release
// their authority and join the winner using a fresh authenticated lane grant.
type Receiver struct {
	ctx              context.Context
	cancel           context.CancelFunc
	initialCtx       context.Context
	cancelInitial    context.CancelCauseFunc
	config           ReceiverConfig
	shareID          v2.ShareID
	mu               sync.Mutex
	runtime          *receiversession.Runtime
	prepared         *liveshare.PreparedReceiver
	first            ReceiverConnection
	remaining        int
	waveID           uint64
	failure          error
	ready            chan struct{}
	workers          sync.WaitGroup
	closeOnce        sync.Once
	stopRuntimeWatch func() bool
	candidates       receiverCandidates
}

func validateReceiverEndpoints(endpoints []string) error {
	if len(endpoints) == 0 || len(endpoints) > MaximumEndpoints {
		return errors.New("receiver relay set requires bounded endpoints")
	}
	seen := make(map[string]bool, len(endpoints))
	for _, endpoint := range endpoints {
		if seen[endpoint] {
			return errors.New("receiver relay endpoints must be unique")
		}
		seen[endpoint] = true
	}
	return nil
}

func NewReceiver(ctx context.Context, config ReceiverConfig) (*Receiver, error) {
	if ctx == nil {
		return nil, errors.New("receiver relay set requires caller lifetime")
	}
	if err := validateReceiverCandidates(config); err != nil {
		return nil, err
	}
	if config.Clock == nil {
		config.Clock = SystemClock{}
	}
	candidates, err := config.candidates()
	if err != nil {
		return nil, err
	}
	return newReceiver(ctx, config, candidates)
}

func newReceiver(ctx context.Context, config ReceiverConfig, candidates receiverCandidates) (*Receiver, error) {
	if !config.Receiver.RootPreloadPolicy.Valid() {
		return nil, session.ErrRuntimeConfig
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(config.Receiver.Capability.ShareID)
	if err != nil {
		return nil, err
	}
	share, err := v2.ShareIDFromBytes(raw)
	if err != nil {
		return nil, err
	}
	if config.Dial == nil {
		config.Dial = DialReceiver
	}
	if config.recovery == nil {
		config.recovery, _ = NewReceiverRecovery(ReceiverRecoveryOptions{Clock: config.Clock})
	}
	refreshDue := candidates.refreshDue()
	eligible, waveID, err := config.recovery.startWave(candidates)
	receiver := &Receiver{config: config, shareID: share, waveID: waveID, candidates: candidates}
	if err != nil && (!refreshDue || isShareWideJoinTerminal(err)) {
		receiver.traceSelection(false)
		if candidates.pending != nil {
			err = errors.Join(candidates.pending.Cause, err)
		}
		return nil, err
	}
	receiver.ctx, receiver.cancel = context.WithCancel(ctx)
	receiver.initialCtx, receiver.cancelInitial = context.WithCancelCause(receiver.ctx)
	receiver.remaining = len(eligible)
	receiver.ready = make(chan struct{})
	if refreshDue {
		receiver.remaining++
	}
	if candidates.canRefresh() {
		receiver.workers.Go(func() { receiver.expandCandidates(candidates) })
	}
	for _, url := range eligible {
		receiver.workers.Add(1)
		go receiver.run(url)
	}
	return receiver, nil
}

func (receiver *Receiver) WaitReady(ctx context.Context) (*receiversession.Runtime, ReceiverConnection, error) {
	select {
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	case <-receiver.ready:
	}
	receiver.mu.Lock()
	defer receiver.mu.Unlock()
	return receiver.runtime, receiver.first, receiver.failure
}

// AllRelaysStopped requires an explicit stop from every route in the link's
// resolved candidate set. Missing directory results and temporary failures
// leave open the possibility of joining the same share again.
func (receiver *Receiver) AllRelaysStopped() bool {
	candidates := receiver.candidateSnapshot()
	return candidates.pending == nil && receiver.config.recovery.allRelaysStopped(candidates.endpoints, receiver.waveID)
}

func (receiver *Receiver) allRelaysFailedDescriptorAuth() bool {
	candidates := receiver.candidateSnapshot()
	return candidates.pending == nil && receiver.config.recovery.allRelaysFailedDescriptorAuth(candidates.endpoints)
}

func (receiver *Receiver) Close() {
	if receiver == nil {
		return
	}
	receiver.closeOnce.Do(func() {
		if receiver.cancelInitial != nil {
			receiver.cancelInitial(nil)
		}
		receiver.cancel()
		receiver.mu.Lock()
		runtime := receiver.runtime
		stopRuntimeWatch := receiver.stopRuntimeWatch
		receiver.mu.Unlock()
		if stopRuntimeWatch != nil {
			stopRuntimeWatch()
		}
		if runtime != nil {
			runtime.BeginClose()
			receiver.recordSenderStop(runtime)
		}
		receiver.workers.Wait()
		if runtime != nil {
			runtime.WaitClosed()
		}
		receiver.mu.Lock()
		prepared := receiver.prepared
		receiver.mu.Unlock()
		if prepared != nil {
			prepared.Close()
		}
	})
}

type admittedLane struct {
	identity session.LaneIdentity
	done     <-chan struct{}
}

func (receiver *Receiver) run(url string) {
	defer receiver.workers.Done()
	initial := true
	var lane admittedLane
	recovery := receiver.config.recovery
	started := receiver.config.Clock.Now()
	for failures := uint32(0); receiver.attemptError(receiver.ctx) == nil; {
		if !initial {
			if err := receiver.waitForDemand(receiver.ctx); err != nil {
				return
			}
		}
		attempt, connection, err := receiver.tryEndpoint(url, &lane)
		superseded := errors.Is(err, errInitialHandshakeSuperseded)
		if !superseded && !receiverEndpointRetryable(err) {
			// Publish the terminal reason before ready releases the join owner,
			// whose cleanup may cancel this worker immediately.
			recovery.observe(url, attempt, ReceiverRecoveryTerminal, 0, receiver.current(), err)
		}
		if initial {
			receiver.finishInitial(url, err)
			initial = false
		}
		if err == nil {
			err = receiver.serveConnectedLane(url, attempt, connection, lane)
			started = receiver.config.Clock.Now()
			failures = 0
		}
		if connection != nil {
			_ = connection.Close()
		}
		runtime := receiver.waitForReadyRuntime()
		if runtime == nil {
			return
		}
		if superseded {
			// Losing the initial race is not a failure of this route: close the
			// attempt as superseded, leave failure backoff unpoisoned, and wait
			// for transfer demand before attaching a secondary lane.
			recovery.observe(url, attempt, ReceiverRecoverySuperseded, 0, runtime, nil)
			started = receiver.config.Clock.Now()
			failures = 0
			continue
		}
		if !receiverEndpointRetryable(err) {
			return
		}
		delay := recovery.scheduleEndpointRetry(url, recovery.retryPace(started, failures), runtime)
		failures++
		if err := receiver.config.Clock.Wait(receiver.ctx, delay, nil); err != nil {
			return
		}
	}
}

func (receiver *Receiver) serveConnectedLane(url string, attempt uint32, connection ReceiverConnection, lane admittedLane) error {
	recovery := receiver.config.recovery
	recovery.observe(url, attempt, ReceiverRecoveryConnected, 0, receiver.current(), nil)
	receiver.waitLane(lane)
	err := retiredLaneError(connection)
	recovery.recordFailure(url, err)
	if !receiverEndpointRetryable(err) {
		recovery.observe(url, attempt, ReceiverRecoveryTerminal, 0, receiver.current(), err)
	}
	return err
}

// Initial failure is coordinated by the share's first-join owner. Once another
// relay publishes a usable runtime, siblings can attach without replacing it.
func (receiver *Receiver) waitForReadyRuntime() *receiversession.Runtime {
	select {
	case <-receiver.ctx.Done():
		return nil
	case <-receiver.ready:
	}
	runtime := receiver.current()
	if receiver.ctx.Err() != nil || runtimeEnding(runtime) {
		return nil
	}
	return runtime
}

func (receiver *Receiver) tryEndpoint(url string, lane *admittedLane) (uint32, ReceiverConnection, error) {
	if err := receiver.attemptError(receiver.ctx); err != nil {
		return 0, nil, err
	}
	recovery := receiver.config.recovery
	attempt, err := recovery.begin(url)
	if err != nil {
		// Completing this initial slot lets another endpoint retry while this one waits.
		return attempt, nil, err
	}
	runtime := receiver.current()
	recovery.observe(url, attempt, ReceiverRecoveryConnecting, 0, runtime, nil)
	ctx, cancel := recovery.options.TimeoutContext(receiver.ctx, receiverAttemptTimeout)
	connection, err := receiver.connectAttempt(ctx, url, lane)
	cancel()
	// Only a dial started before publication can supply a join reply.
	// A secondary lane affects routing, never the proof that a share ended.
	switch {
	case runtime == nil:
		if !errors.Is(err, errInitialHandshakeSuperseded) {
			recovery.recordDialFailure(url, err, receiver.waveID)
		}
	case err != nil:
		recovery.recordFailure(url, err)
	default:
		recovery.mu.Lock()
		recovery.connectedLocked(receiver.waveID)
		recovery.mu.Unlock()
	}
	return attempt, connection, err
}

// retiredLaneError names why a served lane ended. Explicit transport and
// relay-session causes from connection.Err() (including link protocol
// violations and relayv2.ErrSessionRetired from SettlementNotice) return
// directly so they are never misclassified as BandwidthWaitError. Only a
// causeless local close (such as egress-overflow teardown during relay
// congestion) consults optional capacity-pressure evidence.
func retiredLaneError(connection ReceiverConnection) error {
	if err := connection.Err(); err != nil {
		return err
	}
	channel := connection.Channel()
	if channel.State() == framechannel.Closed {
		return framechannel.WithCapacityWait(channel, errRelayLaneClosed)
	}
	return nil
}

func (receiver *Receiver) current() *receiversession.Runtime {
	receiver.mu.Lock()
	defer receiver.mu.Unlock()
	return receiver.runtime
}

var closedReceiverLane = func() <-chan struct{} { done := make(chan struct{}); close(done); return done }()

func (receiver *Receiver) admit(ctx context.Context, connection ReceiverConnection, lane *admittedLane) error {
	config := receiver.config.Receiver
	config.DescriptorObject = connection.Descriptor()
	prepared, err := liveshare.PrepareReceiver(config)
	if err != nil {
		return errors.Join(ErrReceiverAuthentication, err)
	}
	if err = receiver.config.recovery.validateDescriptor(config.DescriptorObject); err != nil {
		prepared.Close()
		if runtime := receiver.current(); runtime != nil && errors.Is(err, ErrReceiverShareChanged) {
			runtime.RejectShareIdentity(err)
		}
		return err
	}
	receiver.mu.Lock()
	runtime := receiver.runtime
	receiver.mu.Unlock()
	if runtime == nil {
		return receiver.connectInitial(ctx, prepared, connection, lane)
	}
	return receiver.attachLane(ctx, runtime, prepared, connection, lane)
}

func (receiver *Receiver) attachLane(ctx context.Context, runtime *receiversession.Runtime, prepared *liveshare.PreparedReceiver, connection ReceiverConnection, lane *admittedLane) error {
	defer prepared.Close()
	if prepared.Descriptor().ShareInstance() != runtime.Descriptor().ShareInstance() || prepared.Descriptor().SyntheticRoot() != runtime.Descriptor().SyntheticRoot() {
		return ErrReceiverAuthentication
	}
	// A lane number is a recyclable session slot, not this endpoint's identity.
	// Another route may have occupied the old slot while the relay was offline.
	grant, err := runtime.RequestLane(ctx, 0)
	if err != nil {
		return err
	}
	channel := connection.Channel()
	_, err = runtime.AttachLane(ctx, grant, channel, transferlanes.RouteRelay)
	err = framechannel.ClassifyDeadline(channel, err)
	if err == nil {
		lane.identity = session.LaneIdentity{ID: grant.LaneID, Epoch: grant.LaneEpoch}
		if done, live := runtime.LaneDone(lane.identity); live {
			lane.done = done
		} else {
			lane.done = closedReceiverLane
		}
	}
	if err == nil && receiver.config.Connected != nil {
		receiver.config.Connected(connection)
	}
	return err
}

// runtimeEnding closes the windows where a generation can no longer admit
// another lane before runtime.Lifetime cancels: last-lane retirement (which
// claims TerminationPathsExhausted under lanes.mu), markClosing during lane
// drain, and explicit DetachLane teardown while awaiting lane.done.
func runtimeEnding(runtime *receiversession.Runtime) bool {
	return runtime == nil || runtime.Stopping() || runtime.PathsExhausted() || !runtime.HasUsableLanes()
}

func (receiver *Receiver) attemptError(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if runtime := receiver.current(); runtime != nil && runtimeEnding(runtime) {
		return session.ErrRuntimeClosed
	}
	return nil
}

func (receiver *Receiver) connectAttempt(ctx context.Context, url string, lane *admittedLane) (ReceiverConnection, error) {
	if err := receiver.attemptError(ctx); err != nil {
		return nil, err
	}
	connection, err := receiver.dial(ctx, url)
	if err == nil && connection == nil {
		err = errors.New("receiver dial returned no connection")
	}
	if err == nil {
		// Dial implementations may finish after cancellation. Such a candidate
		// cannot authenticate a new descriptor or enter the retired generation.
		err = receiver.attemptError(ctx)
	}
	if err == nil {
		err = receiver.admit(ctx, connection, lane)
	}
	return connection, err
}

func (receiver *Receiver) dial(ctx context.Context, url string) (ReceiverConnection, error) {
	return receiver.config.Dial(ctx, relayv2.ReceiverConfig{RelayBaseURL: url, ShareID: receiver.shareID, Dial: receiver.config.DialOptions})
}

func (receiver *Receiver) initialHandshakeContext(ctx context.Context) (context.Context, func()) {
	if receiver.initialCtx == nil {
		return ctx, func() {}
	}
	handshakeCtx, cancel := context.WithCancelCause(ctx)
	if receiver.initialCtx.Err() != nil {
		cancel(context.Cause(receiver.initialCtx))
		return handshakeCtx, func() { cancel(nil) }
	}
	stop := context.AfterFunc(receiver.initialCtx, func() {
		cancel(context.Cause(receiver.initialCtx))
	})
	return handshakeCtx, func() {
		stop()
		cancel(nil)
	}
}

func (receiver *Receiver) connectInitial(ctx context.Context, prepared *liveshare.PreparedReceiver, connection ReceiverConnection, lane *admittedLane) error {
	// Before ClientHello is sent, the dialed channel still has a clean transcript
	// and can attach directly to a runtime published right after admit checked it.
	if runtime := receiver.current(); runtime != nil {
		return receiver.attachLane(ctx, runtime, prepared, connection, lane)
	}
	channel := connection.Channel()
	handshakeCtx, stopHandshake := receiver.initialHandshakeContext(ctx)
	candidate, connectErr := prepared.Connect(handshakeCtx, channel, transferlanes.RouteRelay)
	// Read the locked cancel cause before stopHandshake cancels handshakeCtx so a
	// subsequent attempt-timeout expiry cannot mask an earlier supersession.
	superseded := errors.Is(context.Cause(handshakeCtx), errInitialHandshakeSuperseded)
	stopHandshake()
	if connectErr != nil {
		prepared.Close()
		if superseded && errors.Is(connectErr, context.Canceled) && receiver.ctx.Err() == nil {
			return errInitialHandshakeSuperseded
		}
		return framechannel.ClassifyDeadline(channel, connectErr)
	}
	if err := receiver.publishInitial(ctx, candidate, prepared, connection, lane); err != nil {
		// BeginClose freezes the winning protocol cause. A peer terminal can
		// beat cancellation even when publication reported supersession.
		candidate.BeginClose()
		receiver.recordSenderStop(candidate)
		candidate.WaitClosed()
		prepared.Close()
		if stop := receiver.SenderStop(); stop != nil {
			return stop
		}
		return err
	}
	if receiver.config.Connected != nil {
		receiver.config.Connected(connection)
	}
	return nil
}

func (receiver *Receiver) publishInitial(ctx context.Context, candidate *receiversession.Runtime, prepared *liveshare.PreparedReceiver, connection ReceiverConnection, lane *admittedLane) error {
	published := false
	defer func() {
		// Cancel sibling initial handshakes after releasing publication locks so
		// losing endpoints abort promptly without waiting for a wasted round-trip.
		if published && receiver.cancelInitial != nil {
			receiver.cancelInitial(errInitialHandshakeSuperseded)
		}
	}()
	// An authenticated contradiction can race a still-running handshake. Hold
	// identity authority through publication so rejection either prevents this
	// generation or observes and terminates the published runtime.
	recovery := receiver.config.recovery
	recovery.mu.Lock()
	defer recovery.mu.Unlock()
	if recovery.terminal != nil {
		return recovery.terminal
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	receiver.mu.Lock()
	defer receiver.mu.Unlock()
	if err := receiver.ctx.Err(); err != nil {
		return err
	}
	if receiver.runtime != nil {
		// A completed loser owns a distinct transcript. Its channel cannot be
		// reassigned to the winner, so the endpoint redials before attachment.
		return errInitialHandshakeSuperseded
	}
	var identity session.LaneIdentity
	identity.ID, identity.Epoch = candidate.LaneIdentity()
	done, live := candidate.LaneDone(identity)
	if !live || runtimeEnding(candidate) {
		return errors.Join(session.ErrRuntimeClosed, candidate.Err())
	}
	// Relay waits and dials belong to this session's live authority. Done is a
	// later cleanup boundary and cannot authorize retries during finalization.
	receiver.stopRuntimeWatch = context.AfterFunc(candidate.Lifetime(), func() {
		receiver.recordSenderStop(candidate)
		receiver.cancel()
	})
	recovery.connectedLocked(receiver.waveID)
	receiver.runtime = candidate
	receiver.prepared = prepared
	receiver.first = connection
	lane.identity = identity
	lane.done = done
	receiver.failure = nil
	close(receiver.ready)
	published = true
	return nil
}
func (receiver *Receiver) finishInitial(url string, err error) {
	// Match publication lock order while deciding whether a cached stop
	// needs confirmation before the last worker releases WaitReady.
	recovery := receiver.config.recovery
	recovery.mu.Lock()
	defer recovery.mu.Unlock()
	receiver.mu.Lock()
	defer receiver.mu.Unlock()
	select {
	case <-receiver.ready:
		// A winner or an authenticated sender stop already resolved the race.
		return
	default:
	}
	receiver.remaining--
	var failure *ReceiverJoinFailure
	if !errors.As(receiver.failure, &failure) {
		failure = &ReceiverJoinFailure{}
		receiver.failure = failure
	}
	if err != nil {
		failure.causes = append(failure.causes, err)
	}
	if url != "" && receiverEndpointRetryable(err) {
		failure.retryEndpoints = append(failure.retryEndpoints, url)
	}
	if receiver.remaining == 0 && receiver.candidates.pending == nil && len(failure.retryEndpoints) == 0 && receiver.ctx.Err() == nil {
		for _, endpoint := range recovery.recheckStopsLocked(receiver.candidates.endpoints, receiver.waveID) {
			receiver.remaining++
			receiver.workers.Add(1)
			go receiver.run(endpoint)
		}
	}
	if receiver.remaining == 0 {
		close(receiver.ready)
		receiver.cancelInitial(nil)
	}
}

// Wait for sessioncore to retire this lane rather than racing connection.Done.
// Transport shutdown always closes the lane channel, and retiring the last lane
// cancels runtime.Lifetime before closing lane.done; waking earlier on
// connection.Done can discard buffered terminal frames or schedule an
// in-session retry against a dying generation.
func (receiver *Receiver) waitLane(lane admittedLane) {
	runtime := receiver.current()
	done := lane.done
	if done == nil {
		done = closedReceiverLane
	}
	var lifetimeDone <-chan struct{}
	if lifetime := runtime.Lifetime(); lifetime != nil {
		lifetimeDone = lifetime.Done()
	}
	select {
	case <-receiver.ctx.Done():
	case <-lifetimeDone:
	case <-runtime.Done():
	case <-done:
	}
}
