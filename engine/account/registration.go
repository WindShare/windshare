package account

import (
	"cmp"
	"context"
	"errors"
	"time"

	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/serviceauthority"
	"github.com/windshare/windshare/engine/account/internal/challenge"
)

const (
	workChallenge  = challenge.Work
	emailChallenge = challenge.Email
	// Matches CHALLENGE_SECONDS in the authority's challenge policy.
	authorityChallengeLifetime = 15 * time.Minute
)

func (step *RegistrationStep) awaitsApplication() bool {
	return step != nil && step.Challenge == (Challenge{})
}

func (record Record) sameRegistrationStep(other Record) bool {
	if !record.sameSetup(other) {
		return false
	}
	if record.Registration == nil || other.Registration == nil {
		return record.Registration == other.Registration
	}
	return record.Registration.Challenge == other.Registration.Challenge
}

func (step *RegistrationStep) requiredState() State {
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

// Automatic admission can issue a credential immediately. Once the authority asks
// for user action, even a saved solution from an interrupted run needs a new gesture.
func (service *Service) pendingRegistration(ctx context.Context, record Record, intent registrationIntent, cached *RegistrationStep) (*RegistrationStep, error) {
	if cached != nil {
		return cached, nil
	}
	// Keep the original step for the store comparison. A concurrent delivery
	// must win over a late policy response.
	if service.config.Diagnostics.Enabled() && record.Registration != nil {
		previous := record.Registration.Challenge
		fields := diagnostics.Fields{"previous_mode": diagnostics.Text(previous.Mode)}
		if previous.ExpiresAt > 0 {
			timestampField(fields, "expires_at", time.Unix(int64(previous.ExpiresAt), 0))
		}
		service.emitCommandEvent(ctx, "account_registration_admission_retried", fields)
	}
	return service.submitRegistration(ctx, record, registrationRequest{Intent: intent})
}

type issuanceState uint8

const (
	// A delivery read from the store may have been consumed by a prior process.
	issuanceUnchecked issuanceState = iota
	issuancePendingVerification
	issuanceNeedsCheck
	issuanceAwaitingSave
)

// The origin follows an unresolved issuance only within this process. A new
// setup or challenge retires it together with the state in replaceRecordLocked.
type registrationIssuance struct {
	state    issuanceState
	originID string
}

func (current registrationIssuance) advance(state issuanceState, trace commandTrace) registrationIssuance {
	next := registrationIssuance{state: state}
	if state.lookup() != "" {
		// Retries keep the first submission, even when a background attempt
		// without its own command ID encounters another save failure.
		next.originID = cmp.Or(trace.originID, trace.id, current.originID)
	}
	return next
}

func (service *Service) withRegistrationOrigin(ctx context.Context, record Record) context.Context {
	if !service.config.Diagnostics.Enabled() {
		return ctx
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	if !record.sameRegistrationStep(service.record) {
		return ctx
	}
	return service.withCommandOrigin(ctx, service.workflow.issuance.originID)
}

// Only an interactive submission may spend the short check budget. A negative
// lookup can race issuance; it never authorizes replaying work or an email code.
func (service *Service) resolveRegistration(ctx context.Context, previous Record, original error) error {
	if remoteOutcome(original) != Unconfirmed {
		return original
	}
	service.mu.Lock()
	current := previous.sameRegistrationStep(service.record)
	service.mu.Unlock()
	if !current {
		return original
	}
	if canCheckOutcome(ctx, original) {
		err := service.lookupRegistration(ctx, previous, outcomeCheckTimeout)
		confirmed := err == nil || remoteOutcome(err) == Confirmed
		service.emitOutcomeCheck(ctx, "account_registration_check_completed", original, confirmed, err)
		if confirmed {
			return err
		}
		if authorityDenial(err) != nil {
			// The check established an access restriction, but the submission
			// itself remains unconfirmed. Keep both outcomes on the receipt.
			return errors.Join(original, err)
		}
	}
	service.setIssuance(ctx, previous, issuanceNeedsCheck)
	return original
}

// Register runs one user-requested attempt through issuance or an email handoff.
// The operation lock also keeps a refresh or a double submission from starting a second solve.
func (service *Service) Register(ctx context.Context) (err error) {
	var record Record
	ctx = service.commandContext(ctx, CommandRegister)
	defer func() { err = service.finishCommand(ctx, CommandRegister, record, err) }()
	if service == nil {
		return ErrNotConfigured
	}
	if err := service.lockOperation(ctx); err != nil {
		return err
	}
	defer func() { <-service.operation }()
	record, err = service.syncSelection(ctx, service.initialize, nil)
	if err != nil {
		return err
	}
	if record.Denial != "" {
		return &fault{Kind: "denied", Reason: record.Denial}
	}
	if record.Credential != nil {
		if service.validTicket(record) {
			service.mu.Lock()
			monitor := service.accountViews != 0
			service.mu.Unlock()
			service.transition(ctx, record, Ready, Failure{}, service.ticketRefreshAt(record, service.config.Now(), monitor))
			return nil
		}
		return errAlreadyRegistered
	}
	ctx = service.withRegistrationOrigin(ctx, record)
	now := service.config.Now()
	if record.registrationChallenge().HasEmailCode(now) {
		return service.continueEmailRegistration(ctx, record)
	}
	service.transition(ctx, record, Registering, Failure{}, time.Time{})
	defer func() {
		if err != nil && authorityDenial(err) == nil {
			if isLocalStoreError(err) && remoteOutcome(err) != Confirmed {
				service.mu.Lock()
				service.recordStorageErrorLocked(err)
				service.mu.Unlock()
				return
			}
			// A pause is published by submitRegistration against the surviving setup.
			if DescribeFailure(err).Code != FailureRegistrationUnavailable {
				service.transition(ctx, record, RegistrationRequired, Failure{}, time.Time{})
			}
		}
	}()
	pending, err := service.pendingRegistration(ctx, record, applyRegistration, record.stepForRetry(now))
	if err != nil || pending == nil {
		return service.resolveRegistration(ctx, record, err)
	}
	record.Registration = pending
	proof := *pending
	if proof.Challenge.Mode == emailChallenge {
		service.transitionRegistration(ctx, record, pending)
		return nil
	}
	if !proof.Challenge.ValidWork() {
		return errInvalidRegistrationChallenge
	}
	if proof.WorkSolution == "" {
		service.emitRegistrationVerifying(ctx, proof.Challenge)
		service.setRegistrationProgress(registrationWorkStart)
		proof.WorkSolution, err = service.solve(ctx, proof.Challenge)
		if err != nil {
			return err
		}
		if err := service.saveRegistrationStep(ctx, record, &proof); err != nil {
			return err
		}
		record.Registration = &proof
	}
	service.setRegistrationProgress(registrationSubmitting)
	service.emitRegistrationSubmitting(ctx, proof.Challenge)
	next, err := service.submitRegistration(ctx, record, registrationAnswer(proof.Challenge, proof.WorkSolution))
	if err != nil || next == nil {
		return service.resolveRegistration(ctx, record, err)
	}
	if next.Challenge.Mode == emailChallenge {
		service.transitionRegistration(ctx, record, next)
		return nil
	}
	// A changed policy or source can invalidate completed work. Let the user retry
	// against the newly saved challenge instead of repeatedly consuming their CPU.
	return Rejected.failure(errSetupChanged)
}

// An explicit retry can resolve a delivery restored from disk. Normal code
// entry and passive refresh never wait for this lookup.
func (service *Service) continueEmailRegistration(ctx context.Context, record Record) error {
	service.mu.Lock()
	err := record.checkVerification(service.record)
	issuance := service.workflow.issuance.state
	service.mu.Unlock()
	if err != nil {
		return err
	}
	if issuance != issuancePendingVerification {
		err = service.checkRegistration(ctx, record)
		if !errors.Is(err, errSetupChanged) {
			return CommandResume.bindFailure(record, err)
		}
	}
	// A negative ticket lookup cannot invalidate a live delivery.
	service.transitionRegistration(ctx, record, record.Registration)
	return nil
}

// ResumeRegistration looks up an issuance after an inconclusive verification
// or a failed local commit. The saved proof alone cannot tell a new process
// whether the authority already consumed it.
func (service *Service) ResumeRegistration(ctx context.Context) (err error) {
	var record Record
	if service == nil {
		return CommandResume.bindFailure(record, ErrNotConfigured)
	}
	ctx = service.commandContext(ctx, CommandResume)
	defer func() { err = service.finishCommand(ctx, CommandResume, record, err) }()
	if err := service.lockOperation(ctx); err != nil {
		return err
	}
	defer func() { <-service.operation }()
	record, err = service.syncSelection(ctx, service.load, nil)
	if err != nil {
		return err
	}
	if record.Credential != nil {
		return errAlreadyRegistered
	}
	ctx = service.withRegistrationOrigin(ctx, record)
	return service.checkRegistration(ctx, record)
}

func (service *Service) lookupRegistration(ctx context.Context, record Record, timeout time.Duration) error {
	reply, err := service.lookupTicket(ctx, record, timeout)
	// A setup secret becomes a device credential only after issuance.
	// A negative read can race verification and is not an access denial.
	if refusal := authorityDenial(err); refusal != nil && refusal.code() == FailureInvalidDeviceCredential {
		return Rejected.failure(errSetupChanged)
	}
	return service.finishIssuance(ctx, record, reply, err)
}

func (service *Service) checkRegistration(ctx context.Context, record Record) error {
	if !record.allowsRegistrationLookup() {
		return &fault{Kind: "denied", Reason: record.Denial}
	}
	if record.SetupSecret == "" {
		return errSetupExpired
	}
	// The authority promotes the durable setup secret to the device
	// credential. A ticket lookup cannot create a new account or send mail.
	if _, err := issuedSecret(record, "", false); err != nil {
		return ErrInvalidState
	}
	if service.config.Diagnostics.Enabled() {
		service.emitCommandEvent(ctx, "account_registration_lookup_started", diagnostics.Fields{
			"delivery_revision": diagnostics.Uint(record.registrationChallenge().DeliveryRevision),
			"restricted":        diagnostics.Bool(record.Denial != ""),
		})
	}
	err := service.lookupRegistration(ctx, record, RequestTimeout)
	if errors.Is(err, errSetupChanged) {
		if record.Denial == denialAccountBlocked {
			return service.requireNewRegistrationEmail(ctx, record)
		}
		// The authority did not issue a credential. A still-live code can
		// now be offered again, even if a prior verification timed out.
		service.setIssuance(ctx, record, issuancePendingVerification)
	}
	return err
}

// Registering an existing mailbox consumes its code before the authority
// checks the account block. Only a subsequent negative lookup distinguishes
// that case from a lost reply for an already issued device.
func (service *Service) requireNewRegistrationEmail(ctx context.Context, previous Record) error {
	if err := service.lockLocal(ctx); err != nil {
		return Rejected.failure(storeFailure(errSaveState, err))
	}
	defer func() { <-service.local }()
	record, err := service.updateRecord(ctx, verificationChange, func(current Record) (Record, error) {
		current = service.withVerification(current)
		if err := previous.checkVerification(current); err != nil {
			return Record{}, err
		}
		if current.Denial != "" && current.Denial != denialAccountBlocked {
			return Record{}, ErrSuperseded
		}
		current.Denial = denialUnissuedEmail
		return retireVerification(current).apply(current), nil
	})
	if err == nil || writeApplied(err) {
		service.publishSelection(ctx, record, nil, nil)
		service.setIssuance(ctx, record, issuancePendingVerification)
		if service.config.Diagnostics.Enabled() {
			service.emitCommandEvent(ctx, "account_registration_email_required", diagnostics.Fields{
				"retired_revision": diagnostics.Uint(record.RetiredDeliveryRevision),
			})
		}
		err = errors.Join(errEmailRequired, err)
	}
	return Rejected.failure(err)
}

type registrationIntent string

const (
	inspectRegistration registrationIntent = "inspect"
	applyRegistration   registrationIntent = "apply"
	verifyRegistration  registrationIntent = "verify"
)

type registrationRequest struct {
	Secret    string             `json:"client_secret"`
	Intent    registrationIntent `json:"intent"`
	Challenge string             `json:"challenge,omitempty"`
	Solution  string             `json:"solution,omitempty"`
}

func registrationAnswer(challenge Challenge, solution string) registrationRequest {
	return registrationRequest{Intent: verifyRegistration, Challenge: challenge.ID, Solution: solution}
}

// A nil step means a credential was installed. The authority can also return
// a previous delivery if another process requested email during admission.
func (service *Service) submitRegistration(ctx context.Context, record Record, request registrationRequest) (*RegistrationStep, error) {
	request.Secret = record.SetupSecret
	if service.config.Diagnostics.Enabled() {
		service.emitCommandEvent(ctx, "account_registration_requested", diagnostics.Fields{
			"intent":            diagnostics.Text(string(request.Intent)),
			"delivery_revision": diagnostics.Uint(record.registrationChallenge().DeliveryRevision),
		})
	}
	var result session
	err := service.call(ctx, registrationPath, "", request, &result)
	if remoteOutcome(err) == Rejected {
		switch {
		case request.Intent == verifyRegistration && errors.Is(err, errSetupChanged):
			return nil, service.requireRegistrationRestart(ctx, record, err)
		case errors.Is(err, errRegistrationSending):
			return service.reconcileRegistrationSend(ctx, record)
		case request.Intent == inspectRegistration && errors.Is(err, errRegistrationAvailable):
			step := &RegistrationStep{}
			if err := service.saveRegistrationStep(ctx, record, step); err != nil {
				return nil, Rejected.failure(err)
			}
			return step, nil
		}
	}
	err = service.finishIssuance(ctx, record, result, err)
	failure, ok := errors.AsType[*fault](err)
	if ok && failure.code() == FailureRegistrationUnavailable {
		return nil, service.pauseRegistration(ctx, record, err)
	}
	if !ok || failure.Kind != "verification" {
		return nil, err
	}
	challenge := failure.Challenge
	submitted := record.registrationChallenge()
	verifyingEmail := request.Intent == verifyRegistration && submitted.IsDelivery()
	if !service.acceptsRegistrationPrompt(challenge, record, verifyingEmail) {
		return nil, Rejected.failure(errInvalidRegistrationChallenge)
	}
	step := &RegistrationStep{Challenge: challenge}
	if err := service.saveRegistrationStep(ctx, record, step); err != nil {
		if verifyingEmail && describeStorageFailure(err).Kind != "" {
			return nil, Rejected.failure(errors.Join(service.verificationResult(submitted, challenge), err))
		}
		return nil, Rejected.failure(err)
	}
	if service.config.Diagnostics.Enabled() {
		fields := diagnostics.Fields{
			"delivery_revision": diagnostics.Uint(challenge.DeliveryRevision),
			"mode":              diagnostics.Text(challenge.Mode),
		}
		if challenge.ExpiresAt > 0 {
			timestampField(fields, "expires_at", time.Unix(int64(challenge.ExpiresAt), 0))
		}
		service.emitCommandEvent(ctx, "account_registration_challenge_received", fields)
	}
	return step, nil
}

// A delivery can finish before the conflict reaches this process. Reconcile
// the shared file without replaying the request or discarding solved work.
func (service *Service) reconcileRegistrationSend(ctx context.Context, record Record) (*RegistrationStep, error) {
	latest, err := service.syncSelection(ctx, service.load, nil)
	if err != nil {
		return nil, Rejected.failure(err)
	}
	if !record.sameSetup(latest) {
		return nil, Rejected.failure(ErrSuperseded)
	}
	if latest.registrationChallenge().HasEmailCode(service.config.Now()) {
		return latest.Registration, nil
	}
	return nil, Rejected.failure(errSetupChanged)
}

func (service *Service) registrationSendFailure(ctx context.Context, record Record, err error) error {
	// Unlike verification, a refused send says nothing about the validity of
	// an earlier delivery. Keep its identity even when policy changed.
	failure, ok := errors.AsType[*fault](err)
	prompt := record.registrationChallenge()
	if !ok {
		return err
	}
	switch failure.code() {
	case FailureRegistrationUnavailable:
		if prompt.HasEmailCode(service.config.Now()) {
			service.transition(ctx, record, RegistrationPaused, DescribeFailure(err), time.Time{})
			return err
		}
		return service.pauseRegistration(ctx, record, err)
	case FailureEmailRegistrationDisabled:
		if prompt.Mode == emailChallenge && !prompt.HasEmailCode(service.config.Now()) {
			return service.requireRegistrationRestart(ctx, record, err)
		}
	}
	return err
}

// Admission checks submitted codes first. A send may only retire a step
// without a usable code. The store comparison protects concurrent deliveries.
func (service *Service) pauseRegistration(ctx context.Context, record Record, refusal error) error {
	if record.Registration != nil {
		retired := retireVerification(record)
		writeErr := service.saveVerification(ctx, record, retired)
		if writeErr != nil && !writeApplied(writeErr) {
			return errors.Join(refusal, writeErr)
		}
		record = retired.apply(record)
		refusal = errors.Join(refusal, writeErr)
	}
	service.transition(ctx, record, RegistrationPaused, DescribeFailure(refusal), time.Time{})
	return refusal
}

func (service *Service) requireRegistrationRestart(ctx context.Context, record Record, refusal error) error {
	step := &RegistrationStep{}
	writeErr := service.saveRegistrationStep(ctx, record, step)
	if writeErr == nil || writeApplied(writeErr) {
		service.transitionRegistration(ctx, record, step)
	}
	return errors.Join(refusal, writeErr)
}

func (service *Service) installRegistration(ctx context.Context, record Record, result session) error {
	err := service.install(ctx, record, result, sessionRegistration)
	if remoteOutcome(err) == Confirmed && !writeApplied(err) && describeStorageFailure(err).Kind != "" {
		service.setIssuance(ctx, record, issuanceAwaitingSave)
	}
	return err
}

func (service *Service) setIssuance(ctx context.Context, previous Record, next issuanceState) {
	service.mu.Lock()
	defer service.mu.Unlock()
	if !previous.sameRegistrationStep(service.record) {
		return
	}
	issuance := service.workflow.issuance.advance(next, traceOf(ctx))
	// A confirmed issuance consumes the proof. Retire it and publish the
	// lookup together so observers never offer a second verification.
	if next == issuanceAwaitingSave && previous.Registration != nil {
		service.retainVerificationLocked(ctx, previous, retireVerification(previous))
	}
	changed := service.workflow.issuance.state != next
	service.workflow.issuance = issuance
	if changed {
		service.notifyLocked()
	}
}

func (service *Service) acceptsRegistrationPrompt(challenge Challenge, record Record, verifyingEmail bool) bool {
	if challenge.Mode == emailChallenge && challenge.ID != "" {
		if verifyingEmail {
			// A typo may echo the original delivery across the local expiry boundary.
			return challenge == record.registrationChallenge()
		}
		return challenge.IsDelivery() && challenge.DeliveryRevision > verificationOf(record).revision() &&
			service.acceptsChallengeExpiry(challenge.ExpiresAt)
	}
	return (challenge.ValidWork() || challenge.Mode == emailChallenge && challenge.Bits == 0 && challenge.DeliveryRevision == 0) &&
		service.acceptsChallengeExpiry(challenge.ExpiresAt)
}

// The authority stamps expiry with its own clock, which can run ahead of the client.
func (service *Service) acceptsChallengeExpiry(expiresAt uint64) bool {
	now := uint64(service.config.Now().Unix())
	return expiresAt > now && expiresAt <= now+uint64(authorityChallengeLifetime/time.Second)+serviceauthority.ClockSkew
}

func (service *Service) emitRegistrationVerifying(ctx context.Context, challenge Challenge) {
	if !service.config.Diagnostics.Enabled() {
		return
	}
	service.emitCommandEvent(ctx, "account_registration_verifying", diagnostics.Fields{
		"bits": diagnostics.Uint(uint64(challenge.Bits)),
	})
}

func (service *Service) emitRegistrationSubmitting(ctx context.Context, challenge Challenge) {
	if !service.config.Diagnostics.Enabled() {
		return
	}
	service.emitCommandEvent(ctx, "account_registration_submitting", diagnostics.Fields{
		"mode": diagnostics.Text(challenge.Mode),
	})
}
