package relayset

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/windshare/windshare/connectivity/proxyroute"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/networkendpoint"
	"github.com/windshare/windshare/core/serviceauthority"
	v2 "github.com/windshare/windshare/relay/protocol/v2"
	"github.com/windshare/windshare/transport/relayv2"
)

const (
	senderRelayRecoveryWindow = 55 * time.Second
	senderRelayRetryInitial   = 100 * time.Millisecond
	senderRelayRetryMaximum   = time.Second
	senderRelaySlowRetry      = 30 * time.Second
	senderRelayAttemptTimeout = 10 * time.Second
)

var (
	errParked      = errors.New("network registration parked")
	errReauthorize = errors.New("registration authorization invalidated")
)

type Clock interface {
	Now() time.Time
	// A wake signal ends local backoff. A nil wake leaves only elapsed time or cancellation.
	Wait(context.Context, time.Duration, <-chan struct{}) error
}

type SystemClock struct{}

func (SystemClock) Now() time.Time { return time.Now() }

func (SystemClock) Wait(ctx context.Context, delay time.Duration, wake <-chan struct{}) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-wake:
	case <-timer.C:
	}
	return nil
}

func (lifecycle *SenderLifecycle) recover(ctx context.Context) error {
	lifecycle.recoveryMu.Lock()
	defer lifecycle.recoveryMu.Unlock()
	return lifecycle.recoverOwned(ctx)
}

func (lifecycle *SenderLifecycle) recoverOwned(callerContext context.Context) error {
	if err := lifecycle.recoveryCause(callerContext, lifecycle.recoveryContext); err != nil {
		return err
	}
	lifecycle.mu.Lock()
	terminal := lifecycle.terminalErr
	lifecycle.mu.Unlock()
	if terminal != nil {
		return terminal
	}
	old, err := lifecycle.detachForRecovery()
	if err != nil {
		return err
	}
	lifecycle.retireConnection(old)
	recoveryContext, cancel := context.WithCancel(lifecycle.recoveryContext)
	stopCallerCancellation := context.AfterFunc(callerContext, cancel)
	defer func() { stopCallerCancellation(); cancel() }()
	return lifecycle.recoverRegistration(callerContext, recoveryContext)
}

type recoverySchedule struct {
	deadline         time.Time
	retryAt          time.Time
	delay            time.Duration
	slow             bool
	waitingAnnounced bool
}

func (lifecycle *SenderLifecycle) recoverRegistration(caller, recovery context.Context) error {
	schedule := recoverySchedule{
		deadline: lifecycle.config.Clock.Now().Add(senderRelayRecoveryWindow),
		delay:    senderRelayRetryInitial,
	}
	for number := uint32(1); ; number = nextAttemptNumber(number) {
		if err := lifecycle.waitForServerRetry(caller, recovery); err != nil {
			return err
		}
		// End both local and server waits before acquiring a permit. A
		// standby must never mistake a new handshake for its old backoff.
		if !lifecycle.serverRetryAt.IsZero() || lifecycle.generation == 0 && number > 1 {
			lifecycle.serverRetryAt = time.Time{}
			lifecycle.reportRegistration(RegistrationPending)
		}
		event := Attempt{
			ShareInstance: lifecycle.config.Fresh.ShareInstance, Number: number, State: AttemptStarted,
			Generation: lifecycle.generation, Slow: schedule.slow, Resume: lifecycle.resumeNext,
		}
		if err := lifecycle.runRegistrationAttempt(caller, recovery, &event, &schedule); err != nil {
			return err
		}
		if event.State == AttemptSucceeded {
			return nil
		}
		if !schedule.retryAt.IsZero() {
			if err := lifecycle.waitUntil(recovery, schedule.retryAt, lifecycle.wake); err != nil {
				return lifecycle.attemptCause(caller, recovery, err)
			}
			schedule.retryAt = time.Time{}
			schedule.delay = min(schedule.delay*2, senderRelayRetryMaximum)
		}
	}
}

func (lifecycle *SenderLifecycle) runRegistrationAttempt(caller, recovery context.Context, event *Attempt, schedule *recoverySchedule) error {
	admission, err := lifecycle.acquireRegistrationAttempt(recovery, event.Resume, event.Number)
	if err != nil {
		return lifecycle.attemptCause(caller, recovery, err)
	}
	// Publish a server cooldown to sibling shares before waking the next
	// queued resume. Local backoff always runs outside both permits.
	if admission.releaseControl != nil {
		defer admission.releaseControl()
	}
	started := lifecycle.config.Clock.Now()
	lifecycle.observeRecoveryAttempt(*event)
	dialErr := lifecycle.connectAttempt(caller, recovery, event, admission)
	cause := lifecycle.recoveryCause(caller, recovery)
	proxy := proxyRecovery(dialErr, event.Generation)
	releaseAttemptPermit(admission.permit, cause, dialErr, proxy)
	event.Duration = lifecycle.config.Clock.Now().Sub(started)
	switch {
	case cause != nil:
		return cause
	case dialErr == nil:
		lifecycle.serverRetryAt = time.Time{}
		event.State, event.Generation = AttemptSucceeded, lifecycle.generation
		lifecycle.observeRecoveryAttempt(*event)
		return nil
	case errors.Is(dialErr, errParked):
		event.State = AttemptParked
		lifecycle.observeRecoveryAttempt(*event)
		return nil
	case errors.Is(dialErr, errReauthorize):
		event.State = AttemptAuthorization
		return nil
	}
	if err := lifecycle.anonymousAccessDenied(event, admission.authorization, dialErr); err != nil {
		return err
	}
	if lifecycle.registrationFailed(event, dialErr, proxy) {
		return dialErr
	}
	if err := lifecycle.recoveryCause(caller, recovery); err != nil {
		return err
	}
	// Sibling shares inherit only the server limit. This share also needs
	// its own backoff to decide whether a standby could connect sooner.
	lifecycle.scheduleRetry(event, schedule, proxy)
	problem := proxy.problem()
	// Give the first fast retry a chance to recover silently. This only
	// affects the notice, never the retry clock or standby eligibility.
	if event.Number == 1 && event.NextDelay <= senderRelayRetryInitial && problem == proxyroute.Connection {
		problem = ""
	}
	return lifecycle.markRetrying(problem, schedule.retryAt)
}

func nextAttemptNumber(attempt uint32) uint32 {
	if attempt == ^uint32(0) {
		return attempt
	}
	return attempt + 1
}

func (lifecycle *SenderLifecycle) markRetrying(problem proxyroute.Problem, retryAt time.Time) error {
	lifecycle.mu.Lock()
	defer lifecycle.mu.Unlock()
	if lifecycle.stopping {
		return ErrStopped
	}
	update := RegistrationUpdate{State: RegistrationPending, ProxyProblem: problem}
	if lifecycle.generation == 0 {
		update.State = RegistrationRetrying
		if !lifecycle.serverRetryAt.IsZero() {
			update.ScheduledRetryAt = retryAt
		}
	}
	lifecycle.updateRegistrationLocked(update)
	return nil
}

func (lifecycle *SenderLifecycle) scheduleRetry(event *Attempt, schedule *recoverySchedule, proxy proxyDisposition) {
	now := lifecycle.config.Clock.Now()
	schedule.slow = schedule.slow || !now.Add(schedule.delay).Before(schedule.deadline)
	// Once the proxy is repaired, unrelated failures still get their
	// original fast recovery window.
	event.NextDelay = max(lifecycle.retryDelay(schedule.delay, schedule.slow || proxy.waitingForRepair()), event.ServerRetryAt.Sub(now))
	schedule.retryAt = now.Add(event.NextDelay)
	// Announce the actual wait crossing the fast window without delaying this retry further.
	schedule.slow = schedule.slow || !schedule.retryAt.Before(schedule.deadline)
	lifecycle.observeRecoveryAttempt(*event)
	if schedule.slow && !schedule.waitingAnnounced {
		waiting := *event
		waiting.State, waiting.Failure, waiting.Slow = AttemptWaiting, nil, true
		if proxy != normalRecovery {
			waiting.Failure = event.Failure
		}
		lifecycle.observeRecoveryAttempt(waiting)
		schedule.waitingAnnounced = true
	}
}

func (lifecycle *SenderLifecycle) beginAttempt(ctx context.Context) (AttemptPermit, error) {
	if lifecycle.config.Attempts == nil {
		return nil, nil
	}
	if lifecycle.generation != 0 {
		return lifecycle.config.Attempts.Begin(ctx, nil)
	}
	deferred := false
	permit, err := lifecycle.config.Attempts.Begin(ctx, func(until time.Time) {
		deferred = true
		lifecycle.reportUpdate(RegistrationUpdate{State: RegistrationDeferred, ScheduledRetryAt: until})
	})
	if deferred && err == nil {
		lifecycle.reportRegistration(RegistrationPending)
	}
	return permit, err
}

func releaseAttemptPermit(permit AttemptPermit, cause, dialErr error, proxy proxyDisposition) {
	if permit == nil {
		return
	}
	if proxy == normalRecovery && cause == nil && dialErr != nil && !errors.Is(dialErr, errParked) && !errors.Is(dialErr, errReauthorize) {
		permit.ReleaseFailed()
		return
	}
	permit.Release()
}

func (lifecycle *SenderLifecycle) registrationFailed(event *Attempt, failure error, proxy proxyDisposition) bool {
	event.State, event.Failure = AttemptFailed, failure
	lifecycle.resumeNext, event.Terminal = classifyRegistrationFailure(event.Resume, failure)
	event.Terminal = event.Terminal || proxy == stopProxyRoute
	// A previously admitted route can return 404 during a proxy restart or 403
	// during transient proxy/WAF policy reloads. Only an initial, unsent
	// registration can retire missing routes or Origin-checked 403 refusals.
	if !lifecycle.mayHaveRegistered {
		_, missingRoute := errors.AsType[*relayv2.WebSocketRouteError](failure)
		upgrade, isUpgrade := errors.AsType[*relayv2.WebSocketDialError](failure)
		originForbidden := lifecycle.config.Origin != "" && isUpgrade && upgrade.StatusCode == http.StatusForbidden
		event.Terminal = event.Terminal || missingRoute || originForbidden
	}
	if event.Terminal {
		lifecycle.observeRecoveryAttempt(*event)
		lifecycle.setTerminalError(failure)
	}
	return event.Terminal
}

func (lifecycle *SenderLifecycle) setTerminalError(err error) {
	lifecycle.mu.Lock()
	lifecycle.terminalErr = err
	lifecycle.mu.Unlock()
}

// Synchronous observers may have spent part of the announced wait.
func (lifecycle *SenderLifecycle) waitUntil(ctx context.Context, at time.Time, wake <-chan struct{}) error {
	if remaining := at.Sub(lifecycle.config.Clock.Now()); remaining > 0 {
		return lifecycle.config.Clock.Wait(ctx, remaining, wake)
	}
	return nil
}

// A server deadline belongs to the registration, so it survives a local wake
// and cancellation of the caller that first received the refusal.
func (lifecycle *SenderLifecycle) waitForServerRetry(caller, recovery context.Context) error {
	for {
		if err := lifecycle.recoveryCause(caller, recovery); err != nil {
			return err
		}
		if !lifecycle.serverRetryAt.After(lifecycle.config.Clock.Now()) {
			return nil
		}
		// A wake or a new caller has ended local backoff. The remaining
		// server wait now determines the next attempt.
		if lifecycle.generation == 0 {
			lifecycle.reportUpdate(RegistrationUpdate{State: RegistrationRetrying, ScheduledRetryAt: lifecycle.serverRetryAt})
		}
		if err := lifecycle.waitUntil(recovery, lifecycle.serverRetryAt, nil); err != nil {
			return lifecycle.attemptCause(caller, recovery, err)
		}
	}
}

func (lifecycle *SenderLifecycle) attemptCause(caller, recovery context.Context, err error) error {
	if cause := lifecycle.recoveryCause(caller, recovery); cause != nil {
		return cause
	}
	return err
}

// connectAttempt contains ownership arbitration around one bounded handshake.
// A success observed after cancellation is retired before it can advertise readiness.
func (lifecycle *SenderLifecycle) connectAttempt(caller, recovery context.Context, attempt *Attempt, admission dialAdmission) error {
	resume, authorization := attempt.Resume, admission.authorization
	init := lifecycle.config.Fresh
	var descriptor []byte
	var dialOptions relayv2.DialOptions
	if resume {
		init = lifecycle.resume
		dialOptions = lifecycle.controlDialOptions()
	} else {
		descriptor = lifecycle.config.Descriptor
		dialOptions = lifecycle.registrationDialOptions(authorization)
	}
	dialContext, cancel := context.WithTimeout(recovery, senderRelayAttemptTimeout)
	stageAttempt := *attempt
	dialOptions.ObserveStage = func(stage relayv2.DialStage) {
		event := stageAttempt
		event.State, event.Stage, event.Duration, event.Failure = AttemptStage, stage.Stage, stage.Duration, stage.Failure
		lifecycle.observeRecoveryAttempt(event)
	}
	if !resume {
		lifecycle.startupAnonymous = lifecycle.generation == 0 && authorization.Anonymous
	}
	isAnonymousAttempt := authorization.Anonymous || (resume && lifecycle.startupAnonymous)
	if !lifecycle.allowRecovery() {
		cancel()
		if admission.releaseSource != nil {
			admission.releaseSource()
		}
		authorization.Reservation.Finish(serviceauthority.RegistrationNotSent)
		return ErrStopped
	}
	started := lifecycle.config.Clock.Now()
	connection, err := lifecycle.config.Dialer.Dial(dialContext, relayv2.SenderConfig{
		RelayBaseURL: lifecycle.config.Candidate.PublicURL, Init: init, SenderPrivateKey: lifecycle.config.PrivateKey,
		ResumeToken: lifecycle.config.ResumeToken, Descriptor: descriptor,
		Dial: dialOptions,
	})
	connection.releaseSource = admission.releaseSource
	finished := lifecycle.config.Clock.Now()
	attempt.HandshakeDuration = finished.Sub(started)
	// The slow retry cadence bounds local backoff only. Retry-After is the
	// earliest time this endpoint can register again, even after a wake.
	if delay := relayv2.RetryAfter(err); delay > 0 {
		if until := finished.Add(delay); until.After(lifecycle.serverRetryAt) {
			lifecycle.serverRetryAt = until
		}
		attempt.ServerRetryAt = lifecycle.serverRetryAt
	}
	attribution := lifecycle.recordDialDelivery(resume, attempt, authorization, isAnonymousAttempt, err)
	if err == nil {
		err = dialContext.Err()
	}
	cancel()
	connection = lifecycle.trackObservationConnection(connection)
	if cause := lifecycle.recoveryCause(caller, recovery); cause != nil {
		err = cause
	} else if lifecycle.shouldReauthorizeAnonymousRefusal(resume, isAnonymousAttempt, err, attribution) {
		// Stale cached anonymous admission was refused before the share committed
		// to anonymous attribution. Re-enter authorization with the evicted cache
		// instead of retiring a relay that can still serve account registration.
		lifecycle.startupAnonymous = false
		lifecycle.traceAttribution("relay_anonymous_refused_reauthorizing", attempt, isAnonymousAttempt, attribution)
		err = errReauthorize
	}
	if err == nil && !connection.valid() {
		err = relayv2.ErrProtocol
	}
	if err == nil && admission.permit != nil && !admission.permit.Admit() {
		err = errParked
	}
	if err == nil {
		err = lifecycle.installRecovered(connection, caller, recovery)
		if err != nil && lifecycle.config.Attempts != nil {
			lifecycle.config.Attempts.Unavailable()
		}
	}
	if err != nil {
		lifecycle.retireConnection(connection)
	}
	return err
}

func (lifecycle *SenderLifecycle) allowRecovery() bool {
	if allow := lifecycle.config.AllowRecovery; allow != nil && !allow() {
		lifecycle.StopRecovery()
		return false
	}
	return true
}

func (lifecycle *SenderLifecycle) recordDialDelivery(
	resume bool,
	attempt *Attempt,
	authorization Authorization,
	isAnonymous bool,
	err error,
) serviceauthority.ShareAttribution {
	// Delivery uncertainty survives later failures: a lost acknowledgement can
	// leave a registration that must be resumed and revoked on stop.
	// Explicit pre-registration refusals (AccessDenied, AccessUnavailable,
	// Admission) prove the relay rejected the request before reserving share state.
	_, notSent := errors.AsType[*relayv2.RegistrationNotSentError](err)
	refusedFresh := !resume && isRelayRefusedBeforeRegistration(err)
	delivery := serviceauthority.RegistrationNotSent
	if !notSent && !refusedFresh {
		delivery = serviceauthority.RegistrationMayHaveBeenSent
		lifecycle.mayHaveRegistered = true
		lifecycle.resumeNext = true
	}
	if lifecycle.generation == 0 && isAnonymous && isRelayAccessDenied(err) && lifecycle.config.Candidate.Authorization != nil {
		// Evict a stale positive anonymous cache entry before releasing any
		// pending attribution reservation so waking siblings cannot re-read it.
		lifecycle.config.Candidate.Authorization.InvalidateAnonymous()
	}
	attribution := authorization.Reservation.Finish(delivery)
	if authorization.Reservation != nil && delivery == serviceauthority.RegistrationNotSent {
		lifecycle.traceAttribution("share_attribution_attempt_unsent", attempt, isAnonymous, attribution)
	}
	return attribution
}

func (lifecycle *SenderLifecycle) traceAttribution(name string, attempt *Attempt, anonymous bool, attribution serviceauthority.ShareAttribution) {
	if sink := lifecycle.config.Diagnostics; sink.Enabled() {
		fields := networkendpoint.RelayDiagnosticFields(lifecycle.config.Candidate.PublicURL)
		fields["attempt"] = diagnostics.Uint(uint64(attempt.Number))
		fields["anonymous"] = diagnostics.Bool(anonymous)
		fields["attribution"] = diagnostics.Text(attribution.Name())
		sink.Emit(diagnostics.New(name, fields).Correlate(diagnostics.Fields{"share_instance_id": diagnostics.Identity(attempt.ShareInstance[:])}))
	}
}

func (lifecycle *SenderLifecycle) shouldReauthorizeAnonymousRefusal(
	resume bool,
	isAnonymous bool,
	err error,
	attribution serviceauthority.ShareAttribution,
) bool {
	// A pending share can still be anonymous-only. Preserve the live refusal
	// when this route has no other identity to try after invalidation.
	return lifecycle.generation == 0 && !resume && isAnonymous && isRelayAccessDenied(err) &&
		(attribution == serviceauthority.ShareAttributionPending || attribution == serviceauthority.ShareAttributionAccount) &&
		lifecycle.config.Candidate.Authorization.EligibleForShare()
}

func (lifecycle *SenderLifecycle) anonymousAccessDenied(event *Attempt, authorization Authorization, dialErr error) error {
	// Only initial startup registration (generation == 0) treats an anonymous
	// AccessDenied as a share-incompatible route exclusion. Once this relay
	// already admitted the share (generation > 0), a later AccessDenied signals
	// active revocation or policy refusal and must remain a visible terminal failure.
	isAnonymous := authorization.Anonymous || (event.Resume && lifecycle.startupAnonymous)
	if lifecycle.generation != 0 || !isAnonymous || !isRelayAccessDenied(dialErr) {
		return nil
	}
	authErr := &AuthorizationError{State: AuthorizationAnonymousDisallowed, Cause: dialErr}
	// Report startup anonymous exclusion uniformly on AttemptAuthorization so
	// pre-dial cache hits and post-dial rejections share one event and trace semantics,
	// while preserving the real dial timing and post-dial provenance.
	lifecycle.observeRecoveryAttempt(Attempt{
		ShareInstance: lifecycle.config.Fresh.ShareInstance,
		Number:        event.Number,
		State:         AttemptAuthorization,
		Generation:    lifecycle.generation,
		Authorization: AuthorizationAnonymousDisallowed,
		Failure:       authErr,
		Terminal:      true,
		Duration:      event.Duration,
		AfterDial:     true,
	})
	lifecycle.setTerminalError(authErr)
	return authErr
}

func isRelayAccessDenied(err error) bool {
	relayErr, ok := errors.AsType[*relayv2.RelayError](err)
	return ok && relayErr.Code == v2.ErrorAccessDenied
}

func isRelayRefusedBeforeRegistration(err error) bool {
	relayErr, ok := errors.AsType[*relayv2.RelayError](err)
	if !ok {
		return false
	}
	switch relayErr.Code {
	case v2.ErrorAccessDenied, v2.ErrorAccessUnavailable, v2.ErrorAdmission:
		return true
	default:
		return false
	}
}

func classifyRegistrationFailure(resume bool, failure error) (resumeNext, terminal bool) {
	if _, notSent := errors.AsType[*relayv2.RegistrationNotSentError](failure); notSent {
		// No new registration uncertainty was introduced. Keep the mode selected
		// by earlier attempts, including an authenticated absent RESUME.
		return resume, errors.Is(failure, relayv2.ErrProtocol)
	}
	var relayError *relayv2.RelayError
	if !errors.As(failure, &relayError) {
		return true, errors.Is(failure, relayv2.ErrProtocol)
	}
	switch relayError.Code {
	case v2.ErrorNotFound:
		// Only an authenticated absent RESUME authorizes reuse of the fresh publication.
		return !resume, false
	case v2.ErrorAccessUnavailable, v2.ErrorAdmission:
		// Capacity and access-service refusals occur before share state commits,
		// so fresh attempts must keep their bearer and priority instead of falling
		// back to unauthenticated RESUME.
		return resume, false
	case v2.ErrorAccessDenied, v2.ErrorMalformed, v2.ErrorUnsupportedMode, v2.ErrorShareIDCollision,
		v2.ErrorInvalidProof, v2.ErrorDescriptorInvalid, v2.ErrorStopped:
		return true, true
	default:
		// This includes uncertain REGISTER acknowledgements / AlreadyRegistered,
		// Starting, expired challenges and competing resume claims.
		return true, false
	}
}

func (lifecycle *SenderLifecycle) retryDelay(fast time.Duration, slow bool) time.Duration {
	if !slow {
		return fast
	}
	// Bound injected jitter so scheduler defects cannot cause a hot loop.
	return max(senderRelaySlowRetry/2, min(lifecycle.config.Jitter(senderRelaySlowRetry), senderRelaySlowRetry*3/2))
}
