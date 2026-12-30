package relayset

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/windshare/windshare/core/serviceauthority"
)

// AuthorizationSource owns registration authorization, policy-cache
// invalidation, and publication eligibility for one relay route. Waiting
// results describe the revision to watch and hold no reservation or dial slot.
type AuthorizationSource interface {
	ReserveRegistrationAuthorization() Authorization
	ReserveRecoveryAuthorization() Authorization
	InvalidateAnonymous()
	EligibleForShare() bool
}

type AuthorizationState = serviceauthority.AdmissionState
type Authorization = serviceauthority.RegistrationAuthorization

const (
	AuthorizationReady               = serviceauthority.AdmissionReady
	AuthorizationPendingSetup        = serviceauthority.AdmissionPendingSetup
	AuthorizationPendingAttribution  = serviceauthority.AdmissionPendingAttribution
	AuthorizationAnonymousDisallowed = serviceauthority.AdmissionAnonymousDisallowed
	AuthorizationExpired             = serviceauthority.AdmissionExpired
	AuthorizationTemporaryFailure    = serviceauthority.AdmissionTemporaryFailure
	AuthorizationDenied              = serviceauthority.AdmissionDenied
	AuthorizationUserActionRequired  = serviceauthority.AdmissionUserActionRequired
)

type StaticKey string

func (key StaticKey) ReserveRegistrationAuthorization() Authorization {
	return Authorization{State: AuthorizationReady, Bearer: string(key)}
}

func (key StaticKey) ReserveRecoveryAuthorization() Authorization {
	return key.ReserveRegistrationAuthorization()
}

func (StaticKey) InvalidateAnonymous() {}

func (StaticKey) EligibleForShare() bool { return true }

type AuthorizationError struct {
	State AuthorizationState
	Cause error
}

func (err *AuthorizationError) Error() string {
	state := err.State.Name()
	if state == "" {
		state = fmt.Sprintf("unknown(%d)", err.State)
	}
	if err.Cause == nil {
		return "registration authorization " + state
	}
	return fmt.Sprintf("registration authorization %s: %v", state, err.Cause)
}

func (err *AuthorizationError) Unwrap() error { return err.Cause }

// isShareIncompatibleRouteError reports whether a registration failure means
// only that this route cannot join the share's chosen attribution, allowing the
// relay set to retire it quietly whenever another viable route exists.
func isShareIncompatibleRouteError(err error) bool {
	authErr, ok := errors.AsType[*AuthorizationError](err)
	return ok && authErr.State == AuthorizationAnonymousDisallowed
}

func validBearer(token string) bool {
	if len(token) > MaxAccessKeyBytes {
		return false
	}
	for _, character := range token {
		if character < '!' || character > '~' {
			return false
		}
	}
	return true
}

func (candidate Candidate) reserveAuthorization(recovering bool) Authorization {
	if candidate.Authorization == nil {
		return StaticKey("").ReserveRegistrationAuthorization()
	}
	if recovering {
		return candidate.Authorization.ReserveRecoveryAuthorization()
	}
	return candidate.Authorization.ReserveRegistrationAuthorization()
}

type dialAdmission struct {
	permit         AttemptPermit
	authorization  Authorization
	releaseControl func()
	releaseSource  func()
}

// A source is either held through connection retirement, waiting for capacity
// or a shared check, or backing off after a failed check. Only a dial can
// change registration delivery or consume a handshake attempt.
type SourceReservation struct {
	Release    func()
	Changed    <-chan struct{}
	Failure    error
	RetryAfter time.Duration
}

func (lifecycle *SenderLifecycle) acquireRegistrationAttempt(ctx context.Context, resume bool, attempt uint32) (dialAdmission, error) {
	for {
		admission, err := lifecycle.acquireDial(ctx, resume, attempt)
		if err != nil || lifecycle.config.ReserveSource == nil {
			return admission, err
		}
		source := lifecycle.config.ReserveSource()
		if source.Release != nil {
			admission.releaseSource = source.Release
			return admission, nil
		}
		// Local contention must let a standby run without reporting a failed
		// handshake or holding a permit, ticket or resume slot while asleep.
		admission.authorization.Reservation.Finish(serviceauthority.RegistrationNotSent)
		if admission.releaseControl != nil {
			admission.releaseControl()
		}
		if admission.permit != nil {
			admission.permit.Release()
		}
		if err := lifecycle.waitForSource(ctx, source); err != nil {
			return dialAdmission{}, err
		}
		if lifecycle.generation == 0 {
			lifecycle.reportRegistration(RegistrationPending)
		}
	}
}

func (lifecycle *SenderLifecycle) waitForSource(ctx context.Context, source SourceReservation) error {
	proxy := proxyRecovery(source.Failure, lifecycle.generation)
	if proxy == stopProxyRoute {
		lifecycle.setTerminalError(source.Failure)
		return source.Failure
	}
	if lifecycle.generation == 0 {
		lifecycle.reportRegistration(RegistrationWaitingSource)
	} else if err := lifecycle.markRetrying(proxy, time.Time{}); err != nil {
		return err
	}
	if source.Failure != nil {
		delay := lifecycle.retryDelay(senderRelayRetryInitial, proxy.waitingForRepair())
		return lifecycle.config.Clock.Wait(ctx, max(delay, source.RetryAfter), lifecycle.wake)
	}
	if source.Changed == nil {
		return ErrConfig
	}
	// Another egress may have capacity even if no connection on the previous
	// one has closed. Reacquire the dial permit to recheck shared deadlines.
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-source.Changed:
	case <-lifecycle.wake:
	}
	return nil
}

func (lifecycle *SenderLifecycle) acquireDial(ctx context.Context, resume bool, attempt uint32) (dialAdmission, error) {
	if resume {
		return lifecycle.acquireResume(ctx)
	}
	var announced AuthorizationState
	var lastProxy proxyDisposition
	for {
		permit, err := lifecycle.beginAttempt(ctx)
		if err != nil {
			return dialAdmission{}, err
		}
		// A candidate can wait for a slot longer than a ticket is valid.
		authorization := lifecycle.config.Candidate.reserveAuthorization(lifecycle.generation > 0)
		if authorization.State == AuthorizationReady && validBearer(authorization.Bearer) {
			if announced != 0 {
				lifecycle.reportRegistration(RegistrationPending)
			}
			return dialAdmission{permit: permit, authorization: authorization}, nil
		}
		if permit != nil {
			permit.Release()
		}
		if authorization.State == AuthorizationReady {
			authorization.Reservation.Finish(serviceauthority.RegistrationNotSent)
			return dialAdmission{}, ErrCandidate
		}
		proxy := normalRecovery
		if authorization.State == AuthorizationTemporaryFailure {
			proxy = proxyRecovery(authorization.Cause, lifecycle.generation)
		}
		if announced != authorization.State || proxy != lastProxy {
			lifecycle.observeAuthorizationWait(attempt, authorization, proxy)
			announced, lastProxy = authorization.State, proxy
		}
		if proxy == stopProxyRoute {
			lifecycle.setTerminalError(authorization.Cause)
			return dialAdmission{}, authorization.Cause
		}
		// Allow another route to dial while account or attribution state changes.
		if err := lifecycle.waitAuthorization(ctx, authorization); err != nil {
			return dialAdmission{}, err
		}
	}
}

func (lifecycle *SenderLifecycle) observeAuthorizationWait(attempt uint32, authorization Authorization, proxy proxyDisposition) {
	if authorization.State != AuthorizationAnonymousDisallowed && proxy != stopProxyRoute {
		state := proxy.registrationWait(RegistrationWaitingAuthorization)
		if authorization.State == AuthorizationUserActionRequired {
			state = RegistrationNeedsUserAuthorization
		}
		lifecycle.reportRegistration(state)
	}
	var cause error = &AuthorizationError{State: authorization.State, Cause: authorization.Cause}
	if proxy != normalRecovery {
		cause = authorization.Cause
	}
	lifecycle.observeRecoveryAttempt(Attempt{
		ShareInstance: lifecycle.config.Fresh.ShareInstance,
		Number:        attempt,
		State:         AttemptAuthorization,
		Generation:    lifecycle.generation,
		Authorization: authorization.State,
		Failure:       cause,
		Terminal:      proxy == stopProxyRoute || authorization.State == AuthorizationDenied || authorization.State == AuthorizationAnonymousDisallowed,
	})
}

func (lifecycle *SenderLifecycle) waitAuthorization(ctx context.Context, authorization Authorization) error {
	switch authorization.State {
	case AuthorizationDenied, AuthorizationAnonymousDisallowed:
		authErr := &AuthorizationError{State: authorization.State, Cause: authorization.Cause}
		lifecycle.setTerminalError(authErr)
		return authErr
	case AuthorizationPendingSetup, AuthorizationPendingAttribution, AuthorizationExpired, AuthorizationTemporaryFailure, AuthorizationUserActionRequired:
		if authorization.Changed == nil {
			return errors.Join(ErrCandidate, errors.New("authorization source has no change signal"))
		}
	default:
		return ErrCandidate
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-authorization.Changed:
	case <-lifecycle.wake:
	}
	return nil
}
