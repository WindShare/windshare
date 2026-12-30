package relayset

import (
	"context"
	"errors"
	"fmt"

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

func (key StaticKey) Valid() bool { return validBearer(string(key)) }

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
}

func (lifecycle *SenderLifecycle) acquireRegistrationAttempt(ctx context.Context, resume bool, attempt uint32) (dialAdmission, error) {
	if resume {
		return lifecycle.acquireResume(ctx)
	}
	var announced AuthorizationState
	for {
		permit, err := lifecycle.beginAttempt(ctx)
		if err != nil {
			return dialAdmission{}, err
		}
		// A candidate can wait for a slot longer than a ticket is valid.
		authorization := lifecycle.config.Candidate.reserveAuthorization(lifecycle.generation > 0)
		if authorization.State == AuthorizationReady && validBearer(authorization.Bearer) {
			if announced != 0 {
				lifecycle.showAuthorizationWait(RegistrationPending)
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
		if announced != authorization.State {
			lifecycle.observeAuthorizationWait(attempt, authorization)
			announced = authorization.State
		}
		// Allow another route to dial while account or attribution state changes.
		if err := lifecycle.waitAuthorization(ctx, authorization); err != nil {
			return dialAdmission{}, err
		}
	}
}

func (lifecycle *SenderLifecycle) observeAuthorizationWait(attempt uint32, authorization Authorization) {
	if authorization.State != AuthorizationAnonymousDisallowed {
		state := RegistrationWaitingAuthorization
		if authorization.State == AuthorizationUserActionRequired {
			state = RegistrationNeedsUserAuthorization
		}
		lifecycle.showAuthorizationWait(state)
	}
	terminal := authorization.State == AuthorizationDenied || authorization.State == AuthorizationAnonymousDisallowed
	lifecycle.observeRecoveryAttempt(Attempt{
		ShareInstance: lifecycle.config.Fresh.ShareInstance,
		Number:        attempt,
		State:         AttemptAuthorization,
		Generation:    lifecycle.generation,
		Authorization: authorization.State,
		Failure:       &AuthorizationError{State: authorization.State, Cause: authorization.Cause},
		Terminal:      terminal,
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
