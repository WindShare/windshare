package account

import (
	"context"
	"errors"
	"time"
)

// A delivery replaces the previous code at the authority, even if the local
// write fails. Keep the replacement only while the stored selection and its
// original challenge still match. Neither the entered code nor a credential
// belongs in this temporary state.
type verification struct {
	proof   *Proof
	pending PendingEmail
}

type unsavedVerification struct {
	stored, replacement verification
}

func verificationOf(record Record) verification {
	return verification{proof: record.Proof, pending: record.PendingEmail}
}

func (v verification) matches(record Record) bool {
	return v.pending == record.PendingEmail && (v.proof == record.Proof ||
		v.proof != nil && record.Proof != nil && *v.proof == *record.Proof)
}

func (v verification) apply(record Record) Record {
	record.Proof, record.PendingEmail = v.proof, v.pending
	return record
}

func (service *Service) withVerificationLocked(record Record) Record {
	pending := service.unsavedVerification
	if pending == nil || !sameIdentity(service.record, record) || !pending.stored.matches(record) {
		return record
	}
	if email := pending.replacement.pending.Address; email != "" && record.Profile.Email == email {
		record.PendingEmail = PendingEmail{}
		return record
	}
	return pending.replacement.apply(record)
}

// Before consuming a code that only exists in this process, verify that
// storage has recovered. Normally the delivery is already durable, so there
// is no extra store access on the ordinary verification path.
func (service *Service) prepareVerification(ctx context.Context, record Record, challenge Challenge) error {
	service.mu.Lock()
	pending := service.unsavedVerification
	retained := pending != nil && sameIdentity(service.record, record) && pending.replacement.matches(record)
	service.mu.Unlock()
	if !retained {
		return nil
	}
	if !challenge.hasEmailCode(service.config.Now()) {
		return errEmailCodeRejected
	}
	return service.saveVerification(ctx, record, pending.replacement)
}

// A later delivery to the same account must not make an earlier receipt
// offer a code that has since been replaced.
type deliveryFailure struct {
	id    string
	cause error
}

func (e *deliveryFailure) Error() string { return e.cause.Error() }
func (e *deliveryFailure) Unwrap() error { return e.cause }

func (service *Service) saveDelivery(ctx context.Context, previous Record, next verification) error {
	if err := service.saveVerification(ctx, previous, next); err != nil {
		id := next.pending.Challenge.ID
		if next.proof != nil {
			id = next.proof.Challenge.ID
		}
		return Confirmed.failure(&deliveryFailure{id: id, cause: err})
	}
	return nil
}

func (service *Service) saveProof(ctx context.Context, previous Record, proof *Proof) error {
	return service.saveVerification(ctx, previous, verification{proof: proof})
}

func (service *Service) saveVerification(ctx context.Context, previous Record, next verification) error {
	if err := service.lockLocal(ctx); err != nil {
		service.retainVerification(previous, next)
		return err
	}
	defer func() { <-service.local }()
	record, err := service.updateRecord(ctx, func(current Record) (Record, error) {
		if !sameIdentity(current, previous) {
			return Record{}, ErrSuperseded
		}
		service.mu.Lock()
		effective := service.withVerificationLocked(current)
		service.mu.Unlock()
		if !verificationOf(previous).matches(effective) {
			return Record{}, errSetupChanged
		}
		return next.apply(current), nil
	})
	if err != nil {
		if !errors.Is(err, ErrSuperseded) && !errors.Is(err, errSetupChanged) {
			service.retainVerification(previous, next)
		}
		return err
	}
	service.mu.Lock()
	service.unsavedVerification = nil
	service.adoptLocked(record)
	service.notifyLocked()
	service.mu.Unlock()
	return nil
}

func (service *Service) retainVerification(previous Record, next verification) {
	// A locally solved proof of work still requires a durable checkpoint.
	if next.proof != nil {
		replacesEmail := previous.Proof != nil && previous.Proof.Challenge.Mode == emailChallenge
		if next.proof.Solution != "" || next.proof.Challenge.Mode != emailChallenge && !replacesEmail {
			return
		}
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	service.retainVerificationLocked(previous, next)
}

func (service *Service) retainVerificationLocked(previous Record, next verification) {
	if !sameIdentity(service.record, previous) || !verificationOf(previous).matches(service.record) {
		return
	}
	stored := verificationOf(previous)
	if pending := service.unsavedVerification; pending != nil {
		stored = pending.stored
	}
	service.unsavedVerification = &unsavedVerification{stored: stored, replacement: next}
	service.record = next.apply(service.record)
	if previous.registrationChallenge() != service.record.registrationChallenge() {
		service.registrationLookup = ""
	}
	if service.record.Credential == nil && service.record.Denial == "" && service.state != StorageError {
		state := RegistrationRequired
		if next.proof != nil {
			state = next.proof.Challenge.requiredState()
		}
		service.state, service.issue, service.retryAt = state, Failure{}, time.Time{}
	}
	service.notifyLocked()
}

func (service *Service) verificationResult(submitted, challenge Challenge) error {
	if challenge.Mode != emailChallenge {
		return errSetupChanged
	}
	// The authority may still accept a code as the local clock crosses its deadline.
	if submitted == challenge && challenge.hasEmailCode(service.config.Now()) {
		return errEmailCodeIncorrect
	}
	return errEmailCodeRejected
}
