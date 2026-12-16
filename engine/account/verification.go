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

// The authority binds profile email to the account across device logins.
// Registration proofs have no account yet and stay with their setup secret.
func (record Record) sameVerificationOwner(other Record) bool {
	return record.sameAccount(other) || record.SetupSecret != "" && record.sameSetup(other)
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

// Expiry and consumption can remove the usable ID without starting a new
// delivery. Its revision still distinguishes that step from a later resend.
type deliveryKey struct {
	id       string
	revision uint64
}

func (v verification) deliveryKey() deliveryKey {
	key := deliveryKey{revision: v.revision()}
	if challenge := v.challenge(); challenge.IsDelivery() {
		key.id = challenge.ID
	}
	return key
}

func retireVerification(record Record) verification {
	return verification{retired: verificationOf(record).revision()}
}

// A delivery that could not be saved is never retained as usable in memory.
// Retire its revision locally so an older saved code cannot resurface, while
// keeping registration in the email-required step when applicable.
func (v verification) retireUnsaved() verification {
	retired := verification{retired: v.revision()}
	if v.proof != nil {
		retired.proof = &Proof{Challenge: Challenge{Mode: emailChallenge, ExpiresAt: v.proof.Challenge.ExpiresAt}}
	}
	return retired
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
	return revision > base.revision() && next.supersedes(verificationOf(current))
}

// Delivery order is independent of the device and of the profile revision.
// At the same revision, consumption or rejection wins over a delayed delivery.
func (next verification) supersedes(stored verification) bool {
	revision := next.revision()
	if revision != stored.revision() {
		return revision > stored.revision()
	}
	return revision != 0 && next.retired == revision && stored.challenge().DeliveryRevision == revision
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
			service.notifyLocked()
		}
	})
}

// An unsaved retirement or prompt replacement is known only to this process.
// Deliveries are never retained in memory; failing to save one retires its
// revision locally so the caller must fix storage and request a new code.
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

// Another writer can persist the same retirement or supersede it with a newer
// delivery. Only an exact match means the in-memory state was saved.
func (service *Service) resolveVerificationLocked(record Record) {
	if service.workflow.verification == nil {
		return
	}
	current := verificationOf(service.record)
	switch {
	case !service.record.sameVerificationOwner(record):
		service.releaseVerificationLocked("selection_changed")
	case current.matches(record):
		service.releaseVerificationLocked("saved")
	default:
		service.releaseVerificationLocked("replaced")
	}
}

func (service *Service) withVerificationLocked(record Record) (Record, bool) {
	if !service.record.sameVerificationOwner(record) {
		return record, false
	}
	local := verificationOf(service.record)
	pending := service.workflow.verification
	// A persisted registration can move from email to a work challenge.
	// Only an unsaved change may override that new setup step.
	if record.Credential != nil && local.supersedes(verificationOf(record)) ||
		pending != nil && local.canReplace(pending.base, record) {
		return local.apply(record), true
	}
	return record, false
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
	// Reapplying an unsaved retirement to its unchanged base is routine. The
	// retention event already explains why it is still in memory.
	if pending := service.workflow.verification; pending != nil {
		if fromMemory && pending.base.matches(stored) && local.matches(effective) {
			return
		}
		ctx = service.withCommandOrigin(ctx, pending.origin.id)
	}
	source, other := "store", local
	if fromMemory {
		source, other = "memory", disk
	}
	selected := verificationOf(effective)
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
	case selected.proof != nil || other.proof != nil:
		return "registration_step"
	default:
		return "delivery_changed"
	}
}

// Merge inside the existing store transaction so an issuance or edit also
// checkpoints a newer retirement without a second read or write.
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

// A later delivery to the same account must not make an earlier receipt
// offer a code that has since been replaced.
type deliveryFailure struct {
	delivery deliveryKey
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

func (service *Service) saveProof(ctx context.Context, previous Record, proof *Proof) error {
	next := verification{proof: proof}
	if !proof.Challenge.IsDelivery() {
		next.retired = verificationOf(previous).revision()
	}
	return service.saveVerification(ctx, previous, next)
}

func (service *Service) saveVerification(ctx context.Context, previous Record, next verification) error {
	if err := service.lockLocal(ctx); err != nil {
		service.retainFailedVerification(ctx, previous, next, err)
		return err
	}
	defer func() { <-service.local }()
	base := verificationOf(previous)
	record, err := service.updateRecord(ctx, verificationChange, func(current Record) (Record, error) {
		if !current.sameVerificationOwner(previous) {
			return Record{}, ErrSuperseded
		}
		if !next.canReplace(base, service.withVerification(current)) {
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
			service.retainFailedVerification(ctx, previous, next, err)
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

// A failed save never keeps an unsaved email delivery usable in memory.
// When the commit status is unknown, retain only the retirement of any prior
// delivery so a delayed readback can still adopt the new delivery if it landed.
func (service *Service) retainFailedVerification(ctx context.Context, previous Record, next verification, err error) {
	if !next.challenge().IsDelivery() {
		service.retainVerification(ctx, previous, next)
		return
	}
	if next.matches(previous) {
		return
	}
	if describeStorageFailure(err).Kind == StorageCommitUnknown {
		prior := verificationOf(previous)
		if !prior.challenge().IsDelivery() {
			return
		}
		service.retainVerification(ctx, previous, prior.retireUnsaved())
		return
	}
	service.retainVerification(ctx, previous, next.retireUnsaved())
}

func (service *Service) retainVerification(ctx context.Context, previous Record, next verification) {
	// Usable email deliveries and solved proofs of work require durable storage.
	if next.challenge().IsDelivery() {
		return
	}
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
	if !service.record.sameVerificationOwner(previous) || !next.canReplace(base, service.record) {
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
