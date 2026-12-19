package account

import (
	"context"
	"errors"
	"time"

	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/engine/account/internal/challenge"
)

// The verification state belongs to a single setup or signed-in account.
// Retiring a delivery removes its usable ID but preserves its ordering.
type verification struct {
	registration *RegistrationStep
	pending      PendingEmail
	retired      uint64
}

// The authority binds profile email to the account across device logins.
// Registration proofs have no account yet and stay with their setup secret.
func (record Record) sameVerificationOwner(other Record) bool {
	return record.sameAccount(other) || record.SetupSecret != "" && record.sameSetup(other)
}

func verificationOf(record Record) verification {
	return verification{registration: record.Registration, pending: record.PendingEmail, retired: record.RetiredDeliveryRevision}
}

func (v verification) challenge() Challenge {
	if v.registration != nil {
		return v.registration.Challenge
	}
	return v.pending.Challenge
}

func (v verification) revision() uint64 {
	return max(v.retired, v.challenge().DeliveryRevision)
}

type deliverySource uint8

const (
	noDelivery deliverySource = iota
	sessionDelivery
	storedDelivery
)

// The last adopted store record tells us what a restart would see. Only a
// failed write also needs the original verification step and command trace.
type verificationWorkflow struct {
	published challenge.DeliveryKey
	retained  *retainedVerification
}

func (workflow *verificationWorkflow) source(key challenge.DeliveryKey) deliverySource {
	switch {
	case !key.HasDelivery():
		return noDelivery
	case key == workflow.published:
		return storedDelivery
	default:
		return sessionDelivery
	}
}

func (v verification) deliveryKey() challenge.DeliveryKey {
	return v.challenge().DeliveryKey(v.retired)
}

func retireVerification(record Record) verification {
	return verification{retired: verificationOf(record).revision()}
}

func (v verification) matches(record Record) bool {
	// An older retirement can be learned without changing the active delivery.
	if v.deliveryKey() != verificationOf(record).deliveryKey() || v.pending != record.PendingEmail {
		return false
	}
	return v.registration == record.Registration || v.registration != nil && record.Registration != nil && *v.registration == *record.Registration
}

func (v verification) apply(record Record) Record {
	record.Registration, record.PendingEmail = v.registration, v.pending
	if record.Credential == nil {
		record.RetiredDeliveryRevision = max(record.RetiredDeliveryRevision, v.retired)
	} else {
		record.RetiredDeliveryRevision = v.retired
		record.retireConfirmedEmail()
	}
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
	return revision > base.revision() && next.deliveryKey().Supersedes(verificationOf(current).deliveryKey())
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
			if service.workflow.verification.retained != nil {
				// The ordering barrier still prevents replay of an earlier delivery.
				service.emitVerificationLocked("expired")
			}
			service.notifyLocked()
		}
	})
}

// An unsaved replacement or retirement is known only to this process.
// After restart the authority may reject the last saved challenge, but
// clearing it on startup would also discard valid codes.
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
	service.workflow.verification.retained.origin.addTo(fields)
	service.emitDiagnostic("account_verification_retention_changed", fields)
}

func (service *Service) releaseVerificationLocked(reason string) {
	if service.workflow.verification.retained != nil {
		service.emitVerificationLocked(reason)
		service.workflow.verification.retained = nil
	}
}

// Another writer can persist the very same delivery, replace it, or retire it.
// Only the first case means the in-memory state was successfully saved.
func (service *Service) resolveVerificationLocked(record Record) {
	if service.workflow.verification.retained == nil {
		return
	}
	current := verificationOf(service.record)
	switch {
	case !service.record.sameVerificationOwner(record):
		service.releaseVerificationLocked("selection_changed")
	case current.matches(record):
		service.releaseVerificationLocked("saved")
	case record.RetiredDeliveryRevision >= current.revision() && current.challenge().IsDelivery():
		service.releaseVerificationLocked("retired")
	default:
		service.releaseVerificationLocked("replaced")
	}
}

// A repeated read can settle a write or expose a rollback even when the
// effective record is identical. Speculative transaction reads cannot do so.
func (workflow *verificationWorkflow) changed(stored Record, retained bool) bool {
	return workflow.published != verificationOf(stored).deliveryKey() || workflow.retained != nil && !retained
}

func (service *Service) adoptVerificationLocked(stored Record) Record {
	effective, retained := service.withVerificationLocked(stored)
	service.workflow.verification.published = verificationOf(stored).deliveryKey()
	if !retained {
		service.resolveVerificationLocked(stored)
	}
	return effective
}

func (service *Service) withVerificationLocked(record Record) (Record, bool) {
	if !service.record.sameVerificationOwner(record) {
		return record, false
	}
	local := verificationOf(service.record)
	if service.workflow.verification.overrides(local, record) {
		return local.apply(record), true
	}
	// A restored setup can change steps without undoing an email retirement.
	// Compare the original keys first so a retired delivery loses its proof too.
	if record.Credential == nil {
		record.RetiredDeliveryRevision = max(record.RetiredDeliveryRevision, local.retired)
	}
	return record, false
}

func (workflow *verificationWorkflow) overrides(local verification, record Record) bool {
	key, stored := local.deliveryKey(), verificationOf(record).deliveryKey()
	if key.HasDelivery() {
		// An empty setup or email prompt cannot retire a later delivery. A
		// switch to work is a separate registration step, unless a confirmed
		// send still has to be reconciled against its pre-write prompt.
		if workflow.retained == nil && record.registrationChallenge().Mode == workChallenge {
			return false
		}
		if workflow.source(key) == sessionDelivery {
			return key.RetainOver(stored)
		}
		return key.Supersedes(stored)
	}
	// Without a delivery on either side, a prompt edit is scoped to the
	// exact step it replaced. Profile retirements still follow account order.
	return (record.Credential != nil || stored.HasDelivery()) && key.Supersedes(stored) ||
		workflow.retained != nil && local.canReplace(workflow.retained.base, record)
}

// Solving a work challenge can change its proof while leaving an earlier
// email retirement intact. Only changes to the delivery itself are relevant.
func (v verification) sameDelivery(other verification) bool {
	if v.revision() != other.revision() {
		return false
	}
	a, b := v.challenge(), other.challenge()
	return a == b || !a.IsDelivery() && !b.IsDelivery()
}

// An update can consult the same delivery several times before rejecting
// it. Report the selection published to readers, never a speculative edit.
func (service *Service) emitVerificationMergeLocked(ctx context.Context, stored, effective Record, fromMemory bool) {
	if !service.record.sameVerificationOwner(stored) {
		return
	}
	local, disk := verificationOf(service.record), verificationOf(stored)
	if local.sameDelivery(disk) {
		return
	}
	// Reapplying an unsaved delivery to its unchanged base is routine. The
	// retention event already explains why it is still in memory.
	if pending := service.workflow.verification.retained; pending != nil {
		if fromMemory && pending.base.matches(stored) && local.matches(effective) {
			return
		}
		ctx = service.withCommandOrigin(ctx, pending.origin.id)
	}
	selected := verificationOf(effective)
	source, other := "store", local
	if !selected.sameDelivery(disk) {
		source, other = "memory", disk
	}
	service.emitCommandEvent(ctx, "account_verification_merged", diagnostics.Fields{
		"registration":       diagnostics.Bool(stored.Credential == nil),
		"source":             diagnostics.Text(source),
		"reason":             diagnostics.Text(selected.mergeReason(other)),
		"memory_revision":    diagnostics.Uint(local.revision()),
		"stored_revision":    diagnostics.Uint(disk.revision()),
		"effective_revision": diagnostics.Uint(selected.revision()),
	})
}

// A successful transaction may checkpoint a delivery, replace one from
// another writer or retire a consumed code without a separate store read.
func addVerificationCommit(fields diagnostics.Fields, before, after Record) {
	if !before.sameVerificationOwner(after) {
		return
	}
	previous, published := verificationOf(before), verificationOf(after)
	if previous.sameDelivery(published) {
		return
	}
	fields["previous_revision"] = diagnostics.Uint(previous.revision())
	fields["published_revision"] = diagnostics.Uint(published.revision())
	fields["verification_change"] = diagnostics.Text(published.mergeReason(previous))
}

// Describe the selected result without running the ordering policy again.
// Registration can change steps without advancing the delivery revision.
func (selected verification) mergeReason(other verification) string {
	switch {
	case selected.retired != 0 && !selected.challenge().IsDelivery():
		return "retired"
	case selected.revision() > other.revision():
		return "newer_revision"
	case selected.registration != nil || other.registration != nil:
		return "registration_step"
	default:
		return "delivery_changed"
	}
}

// Merge inside the existing store transaction so an issuance or edit also
// checkpoints a newer delivery without a second read or write.
func (service *Service) withVerification(record Record) Record {
	service.mu.Lock()
	defer service.mu.Unlock()
	effective, _ := service.withVerificationLocked(record)
	return effective
}

func (record Record) checkVerification(current Record) error {
	if !record.sameSessionSource(current) {
		return ErrSuperseded
	}
	if !verificationOf(record).matches(current) {
		return errSetupChanged
	}
	return nil
}

type deliveryIntent uint8

const (
	verifyDelivery deliveryIntent = iota
	replaceDelivery
)

// A failed checkpoint must neither consume a code nor spend another email
// quota slot. A stored challenge and a plain prompt need no additional I/O.
func (service *Service) prepareDelivery(ctx context.Context, record Record, intent deliveryIntent) error {
	delivery := verificationOf(record)
	key := delivery.deliveryKey()
	service.mu.Lock()
	err := record.checkVerification(service.record)
	if err != nil || service.workflow.verification.source(key) != sessionDelivery {
		service.mu.Unlock()
		return err
	}
	if pending := service.workflow.verification.retained; pending != nil {
		ctx = service.withCommandOrigin(ctx, pending.origin.id)
	}
	service.mu.Unlock()
	if intent == verifyDelivery && !delivery.challenge().HasEmailCode(service.config.Now()) {
		return errEmailCodeRejected
	}
	if err := service.saveVerification(ctx, record, delivery); err != nil {
		if describeStorageFailure(err).Kind != "" {
			return &deliveryFailure{delivery: key, cause: err}
		}
		return err
	}
	// Waiting for the file lock can outlast the remaining lifetime of a code.
	if intent == verifyDelivery && !delivery.challenge().HasEmailCode(service.config.Now()) {
		return errEmailCodeRejected
	}
	// Saving an account's delivery may have discovered a new device. The
	// subsequent request still carries the original device's credential.
	service.mu.Lock()
	defer service.mu.Unlock()
	return record.checkVerification(service.record)
}

// A checkpoint and a confirmed send can both fail to publish a delivery.
// Their write targets are independent of whether a request reached the authority.
type deliveryFailure struct {
	delivery challenge.DeliveryKey
	cause    error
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
		return Confirmed.failure(&deliveryFailure{delivery: next.deliveryKey(), cause: err})
	}
	return nil
}

func (service *Service) saveRegistrationStep(ctx context.Context, previous Record, step *RegistrationStep) error {
	next := verification{registration: step}
	if !step.Challenge.IsDelivery() {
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
		if !current.sameVerificationOwner(previous) {
			return Record{}, ErrSuperseded
		}
		current = service.withVerification(current)
		// An inspection can learn the same delivery as the original sender.
		// Whichever process saves it second has already reached its target.
		if next.registration != nil && next.registration.Challenge.IsDelivery() && next.matches(current) {
			return current, nil
		}
		if !next.canReplace(base, current) {
			return Record{}, errSetupChanged
		}
		return next.apply(current), nil
	})
	if err != nil && !writeApplied(err) {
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
	return err
}

func (service *Service) retainVerification(ctx context.Context, previous Record, next verification) {
	// A rejected answer can echo an already stored challenge. A failed
	// rewrite must not downgrade that delivery to session-only.
	if next.matches(previous) {
		return
	}
	// A locally solved proof of work still requires a durable checkpoint.
	if next.registration != nil {
		replacesEmail := previous.Registration != nil && previous.Registration.Challenge.Mode == emailChallenge
		if next.registration.WorkSolution != "" || next.registration.Challenge.Mode != emailChallenge && !replacesEmail {
			return
		}
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	service.retainVerificationLocked(ctx, previous, next)
}

func (service *Service) retainVerificationLocked(ctx context.Context, previous Record, next verification) {
	base := verificationOf(previous)
	if !service.record.sameVerificationOwner(previous) || !next.canReplace(base, service.record) {
		return
	}
	pending := service.workflow.verification.retained
	changed := pending == nil || !next.matches(service.record)
	if changed {
		if pending != nil {
			// A replacement still has to reconcile against the original disk state.
			base = pending.base
			service.releaseVerificationLocked("replaced")
		}
		service.workflow.verification.retained = &retainedVerification{base: base, origin: traceOf(ctx)}
	}
	service.replaceRecordLocked(next.apply(service.record))
	if changed {
		service.emitVerificationLocked("retained")
	}
	if service.record.Credential == nil && service.record.Denial == "" && service.state != StorageError {
		state := next.registration.requiredState()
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
