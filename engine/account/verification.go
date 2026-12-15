package account

import (
	"context"
	"errors"
	"time"

	"github.com/windshare/windshare/core/diagnostics"
)

// The verification state belongs to a single setup or signed-in account.
// Retiring a delivery removes its usable ID but preserves its ordering.
type verification struct {
	proof   *Proof
	pending PendingEmail
	retired uint64
}

func verificationOf(record Record) verification {
	return verification{proof: record.Proof, pending: record.PendingEmail, retired: record.RetiredDeliveryRevision}
}

func (v verification) challenge() Challenge {
	if v.proof != nil {
		return v.proof.Challenge
	}
	return v.pending.Challenge
}

func (v verification) revision() uint64 {
	return max(v.retired, v.challenge().DeliveryRevision)
}

func retireVerification(record Record) verification {
	return verification{retired: verificationOf(record).revision()}
}

func (v verification) matches(record Record) bool {
	return v.retired == record.RetiredDeliveryRevision && v.pending == record.PendingEmail && (v.proof == record.Proof ||
		v.proof != nil && record.Proof != nil && *v.proof == *record.Proof)
}

func (v verification) apply(record Record) Record {
	record.Proof, record.PendingEmail, record.RetiredDeliveryRevision = v.proof, v.pending, v.retired
	record.retireConfirmedEmail()
	return record
}

// Only an accepted delivery advances the authority's order. A prompt, a
// retry and a refusal all belong to the exact challenge that was submitted.
// This rule also applies when replaying a change held only in this process.
func (next verification) canReplace(base verification, current Record) bool {
	revision := next.revision()
	if revision == base.revision() {
		return base.matches(current)
	}
	if revision < base.revision() {
		return false
	}
	stored := verificationOf(current)
	if revision == stored.revision() {
		// A locally retired delivery may have reached disk in the meantime.
		// Never restore it when the order of those two writes is reversed.
		return next.retired == revision && stored.challenge().DeliveryRevision == revision
	}
	return revision > stored.revision()
}

// An idle dialog still needs a new snapshot when a code expires. Only arm
// a single wake for a live delivery, without polling or contacting the issuer.
func (service *Service) scheduleDeliveryExpiryLocked(next Challenge) {
	if service.deliveryExpiry != nil {
		service.deliveryExpiry.Stop()
		service.deliveryExpiry = nil
	}
	now := service.config.Now()
	if service.ctx.Err() != nil || !next.HasEmailCode(now) {
		return
	}
	delay := time.Unix(int64(next.ExpiresAt), 0).Sub(now)
	service.deliveryExpiry = time.AfterFunc(delay, func() {
		service.mu.Lock()
		defer service.mu.Unlock()
		if service.ctx.Err() == nil && verificationOf(service.record).challenge() == next {
			service.deliveryExpiry = nil
			if service.workflow.verification != nil {
				// The ordering barrier still prevents replay of an earlier delivery.
				service.emitVerificationLocked("expired")
			}
			service.notifyLocked()
		}
	})
}

type retainedVerification struct {
	base   verification
	origin commandTrace
}

func (service *Service) emitVerificationLocked(reason string) {
	if !service.config.Diagnostics.Enabled() {
		return
	}
	current := verificationOf(service.record)
	fields := diagnostics.Fields{
		"reason":            diagnostics.Text(reason),
		"delivery_revision": diagnostics.Uint(current.revision()),
		"has_delivery":      diagnostics.Bool(current.challenge().IsDelivery()),
	}
	service.workflow.verification.origin.addTo(fields)
	service.emitDiagnostic("account_verification_retention_changed", fields)
}

func (service *Service) releaseVerificationLocked(reason string) {
	if service.workflow.verification != nil {
		service.emitVerificationLocked(reason)
		service.workflow.verification = nil
	}
}

// Another writer can persist the very same delivery, replace it, or retire it.
// Only the first case means the in-memory state was successfully saved.
func (service *Service) resolveVerificationLocked(record Record) {
	if service.workflow.verification == nil {
		return
	}
	current := verificationOf(service.record)
	switch {
	case current.matches(record):
		service.releaseVerificationLocked("saved")
	case record.RetiredDeliveryRevision >= current.revision() && current.challenge().IsDelivery():
		service.releaseVerificationLocked("retired")
	default:
		service.releaseVerificationLocked("replaced")
	}
}

func (service *Service) withVerificationLocked(record Record) (Record, bool) {
	pending := service.workflow.verification
	if pending == nil || !sameIdentity(service.record, record) {
		return record, false
	}
	next := verificationOf(service.record)
	if !next.canReplace(pending.base, record) {
		return record, false
	}
	return next.apply(record), true
}

// Before consuming a code that only exists in this process, verify that
// storage has recovered. Normally the delivery is already durable, so there
// is no extra store access on the ordinary verification path.
func (service *Service) prepareVerification(ctx context.Context, record Record, challenge Challenge) error {
	service.mu.Lock()
	current, retained := service.record, service.workflow.verification != nil
	service.mu.Unlock()
	if !sameIdentity(current, record) {
		return ErrSuperseded
	}
	if !verificationOf(record).matches(current) {
		return errSetupChanged
	}
	if !retained {
		return nil
	}
	if !challenge.HasEmailCode(service.config.Now()) {
		return errEmailCodeRejected
	}
	return service.saveVerification(ctx, record, verificationOf(record))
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
	delivery := next.challenge()
	if !delivery.IsDelivery() || !service.acceptsChallengeExpiry(delivery.ExpiresAt) ||
		delivery.DeliveryRevision <= verificationOf(previous).revision() {
		return Unconfirmed.failure(errInvalidRegistrationChallenge)
	}
	if err := service.saveVerification(ctx, previous, next); err != nil {
		return Confirmed.failure(&deliveryFailure{id: delivery.ID, cause: err})
	}
	return nil
}

func (service *Service) saveProof(ctx context.Context, previous Record, proof *Proof) error {
	next := verification{proof: proof}
	if !proof.Challenge.IsDelivery() {
		next.retired = verificationOf(previous).revision()
	}
	return service.saveVerification(ctx, previous, next)
}

func (service *Service) saveVerification(ctx context.Context, previous Record, next verification) error {
	if err := service.lockLocal(ctx); err != nil {
		service.retainVerification(ctx, previous, next)
		return err
	}
	defer func() { <-service.local }()
	base := verificationOf(previous)
	record, err := service.updateRecord(ctx, verificationChange, func(current Record) (Record, error) {
		if !sameIdentity(current, previous) {
			return Record{}, ErrSuperseded
		}
		service.mu.Lock()
		effective, _ := service.withVerificationLocked(current)
		service.mu.Unlock()
		if !next.canReplace(base, effective) {
			return Record{}, errSetupChanged
		}
		return next.apply(current), nil
	})
	if err != nil {
		if errors.Is(err, errSetupChanged) && service.config.Diagnostics.Enabled() {
			service.emitCommandEvent(ctx, "account_verification_superseded", diagnostics.Fields{
				"base_revision":     diagnostics.Uint(base.revision()),
				"current_revision":  diagnostics.Uint(verificationOf(record).revision()),
				"incoming_revision": diagnostics.Uint(next.revision()),
			})
		}
		if !errors.Is(err, ErrSuperseded) && !errors.Is(err, errSetupChanged) {
			service.retainVerification(ctx, previous, next)
		}
		return err
	}
	service.mu.Lock()
	service.resolveVerificationLocked(record)
	service.adoptLocked(record)
	service.notifyLocked()
	service.mu.Unlock()
	return nil
}

func (service *Service) retainVerification(ctx context.Context, previous Record, next verification) {
	// A locally solved proof of work still requires a durable checkpoint.
	if next.proof != nil {
		replacesEmail := previous.Proof != nil && previous.Proof.Challenge.Mode == emailChallenge
		if next.proof.Solution != "" || next.proof.Challenge.Mode != emailChallenge && !replacesEmail {
			return
		}
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	service.retainVerificationLocked(ctx, previous, next)
}

func (service *Service) retainVerificationLocked(ctx context.Context, previous Record, next verification) {
	base := verificationOf(previous)
	if !sameIdentity(service.record, previous) || !next.canReplace(base, service.record) {
		return
	}
	pending := service.workflow.verification
	changed := pending == nil || !next.matches(service.record)
	if changed {
		if pending != nil {
			// A replacement still has to reconcile against the original disk state.
			base = pending.base
			service.releaseVerificationLocked("replaced")
		}
		service.workflow.verification = &retainedVerification{base: base, origin: traceOf(ctx)}
	}
	service.replaceRecordLocked(next.apply(service.record))
	if changed {
		service.emitVerificationLocked("retained")
	}
	if previous.registrationChallenge() != service.record.registrationChallenge() {
		service.workflow.issuance = issuanceNone
	}
	if service.record.Credential == nil && service.record.Denial == "" && service.state != StorageError {
		state := RegistrationRequired
		if next.proof != nil {
			state = requiredState(next.proof.Challenge)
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
	if submitted == challenge && challenge.HasEmailCode(service.config.Now()) {
		return errEmailCodeIncorrect
	}
	return errEmailCodeRejected
}
