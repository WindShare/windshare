package account

import (
	"context"
	"time"

	"github.com/windshare/windshare/engine/account/internal/challenge"
)

// A saved step reserves the setup for an explicit application. Without a
// challenge, a new share may need to inspect policy or already know to wait.
type registrationStage string

const (
	recheckPolicy    registrationStage = "recheck_policy"
	awaitApplication registrationStage = "await_application"
)

// Only a fresh setup may accept automatic registration on a passive retry.
// Expiry removes a usable proof, never the user's choice of mailbox.
func (step *RegistrationStep) refreshIntent() registrationIntent {
	if step == nil {
		return applyRegistration
	}
	return inspectRegistration
}

func (step *RegistrationStep) awaitsApplication() bool {
	return step != nil && step.Stage == awaitApplication
}

func (record Record) sameRegistrationStep(other Record) bool {
	if !record.sameSetup(other) {
		return false
	}
	if record.Registration == nil || other.Registration == nil {
		return record.Registration == other.Registration
	}
	return record.Registration.Stage == other.Registration.Stage &&
		record.Registration.Challenge == other.Registration.Challenge
}

func (step *RegistrationStep) requiredState() State {
	if step != nil && step.Stage == recheckPolicy {
		return Pending
	}
	if step != nil && step.Challenge.Mode == emailChallenge {
		return EmailRequired
	}
	return RegistrationRequired
}

// A saved step becomes the expected state for this transition. A newer
// delivery observed between the commit and notification takes priority.
func (service *Service) transitionRegistration(ctx context.Context, record Record, step *RegistrationStep) {
	record.Registration = step
	service.transition(ctx, record, step.requiredState(), Failure{}, time.Time{})
}

func (record Record) liveStep(now time.Time) *RegistrationStep {
	if record.Registration == nil || record.Registration.Challenge.ExpiresAt <= uint64(now.Unix()) {
		return nil
	}
	return record.Registration
}

// An address prompt only describes the last admission policy. A background
// share can wait on it, but an explicit retry should check the current policy.
func (record Record) stepForRetry(now time.Time) *RegistrationStep {
	if record.registrationChallenge().EmailState(now) == challenge.AwaitingDelivery {
		return nil
	}
	return record.liveStep(now)
}

// A refused send and a valid code can coexist. Projection at the caller's
// clock keeps a share and its account view in sync as the code expires.
func (service *Service) registrationStatusLocked(state State, now time.Time) (State, Failure) {
	switch state {
	case Pending, RegistrationRequired, EmailRequired:
		if pause := service.workflow.mailPause; pause.Code != "" &&
			service.workflow.issuance.state.lookup() == "" && !service.record.registrationChallenge().HasEmailCode(now) {
			return RegistrationPaused, pause
		}
	}
	return state, service.issue
}
