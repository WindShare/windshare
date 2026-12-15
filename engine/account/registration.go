package account

import (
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

func requiredState(challenge Challenge) State {
	if challenge.Mode == emailChallenge {
		return EmailRequired
	}
	return RegistrationRequired
}

// A saved prompt becomes the expected challenge for this transition. A
// newer delivery observed between the commit and notification takes priority.
func (service *Service) transitionPrompt(record Record, challenge Challenge) {
	record.Proof = &Proof{Challenge: challenge}
	service.transition(record, requiredState(challenge), Failure{}, time.Time{})
}

// Automatic admission can issue a credential immediately. Once the authority asks
// for user action, even a saved solution from an interrupted run needs a new gesture.
func (service *Service) pendingRegistration(ctx context.Context, record Record) (*Proof, error) {
	if proof := record.Proof; proof != nil && proof.Challenge.ExpiresAt > uint64(service.config.Now().Unix()) {
		return proof, nil
	}
	challenge, err := service.submitRegistration(ctx, record, nil)
	if err != nil || challenge == nil {
		return nil, err
	}
	return &Proof{Challenge: *challenge}, nil
}

type issuanceState uint8

const (
	issuanceNone issuanceState = iota
	issuanceUnknown
	issuanceAwaitingSave
)

// Only an interactive submission may spend the short check budget. A negative
// lookup can race issuance; it never authorizes replaying work or an email code.
func (service *Service) resolveRegistration(ctx context.Context, previous Record, original error) error {
	if remoteOutcome(original) != Unconfirmed {
		return original
	}
	service.mu.Lock()
	current := sameIdentity(previous, service.record) && previous.registrationChallenge() == service.record.registrationChallenge()
	service.mu.Unlock()
	if !current {
		return original
	}
	if canCheckOutcome(ctx, original) {
		reply, err := service.lookupTicket(ctx, previous, outcomeCheckTimeout)
		if err == nil {
			err = service.installRegistration(ctx, previous, reply)
		}
		confirmed := err == nil || remoteOutcome(err) == Confirmed
		service.emitOutcomeCheck("account_registration_check_completed", previous, confirmed, err)
		if confirmed {
			return err
		}
	}
	service.setIssuance(previous, issuanceUnknown)
	return original
}

// Register runs one user-requested attempt through issuance or an email handoff.
// The operation lock also keeps a refresh or a double submission from starting a second solve.
func (service *Service) Register(ctx context.Context) (err error) {
	var record Record
	defer func() { err = CommandRegister.bindFailure(record, err) }()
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
	if record.Credential != nil {
		if service.validTicket(record) {
			service.mu.Lock()
			monitor := service.accountViews != 0
			service.mu.Unlock()
			service.transition(record, Ready, Failure{}, service.ticketRefreshAt(record, service.config.Now(), monitor))
			return nil
		}
		if record.Denial != "" {
			return &fault{Kind: "denied", Reason: record.Denial}
		}
		return errAlreadyRegistered
	}
	service.transition(record, Registering, Failure{}, time.Time{})
	defer func() {
		if err != nil {
			var challengeID string
			if record.Proof != nil {
				challengeID = record.Proof.Challenge.ID
			}
			service.emitRegistrationFailed(challengeID, CommandRegister.bindFailure(record, err))
			if isLocalStoreError(err) && remoteOutcome(err) != Confirmed {
				service.mu.Lock()
				service.recordStorageErrorLocked(err)
				service.mu.Unlock()
				return
			}
			service.transition(record, RegistrationRequired, Failure{}, time.Time{})
		}
	}()
	pending, err := service.pendingRegistration(ctx, record)
	if err != nil || pending == nil {
		return service.resolveRegistration(ctx, record, err)
	}
	record.Proof = pending
	proof := *pending
	if proof.Challenge.Mode == emailChallenge {
		service.transitionPrompt(record, proof.Challenge)
		return nil
	}
	if !proof.Challenge.ValidWork() {
		return errInvalidRegistrationChallenge
	}
	if proof.Solution == "" {
		service.emitRegistrationVerifying(proof.Challenge)
		service.setRegistrationProgress(registrationWorkStart)
		proof.Solution, err = service.solve(ctx, proof.Challenge)
		if err != nil {
			return err
		}
		if err := service.saveProof(ctx, record, &proof); err != nil {
			return err
		}
		record.Proof = &proof
	}
	service.setRegistrationProgress(registrationSubmitting)
	service.emitRegistrationSubmitting(proof.Challenge.ID)
	challenge, err := service.submitRegistration(ctx, record, &proof)
	if err != nil || challenge == nil {
		return service.resolveRegistration(ctx, record, err)
	}
	if challenge.Mode == emailChallenge {
		service.transitionPrompt(record, *challenge)
		return nil
	}
	// A changed policy or source can invalidate completed work. Let the user retry
	// against the newly saved challenge instead of repeatedly consuming their CPU.
	return Rejected.failure(errSetupChanged)
}

// ResumeRegistration looks up an issuance after an inconclusive verification
// or a failed local commit. The saved proof alone cannot tell a new process
// whether the authority already consumed it.
func (service *Service) ResumeRegistration(ctx context.Context) (err error) {
	var record Record
	if service == nil {
		return CommandResume.bindFailure(record, ErrNotConfigured)
	}
	defer func() {
		err = CommandResume.bindFailure(record, err)
		if err != nil {
			service.emitRegistrationFailed("", err)
		}
	}()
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
	if record.Denial != "" {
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
	err = service.requestTicket(ctx, record)
	if errors.Is(err, errSetupChanged) {
		// The authority did not issue a credential. A still-live code can
		// now be offered again, even if a prior verification timed out.
		service.setIssuance(record, issuanceNone)
	}
	return err
}

// A successful issuance and a new challenge are distinct outcomes for both callers.
func (service *Service) submitRegistration(ctx context.Context, record Record, proof *Proof) (*Challenge, error) {
	request := struct {
		Secret    string  `json:"client_secret"`
		Challenge *string `json:"challenge"`
		Solution  *string `json:"solution"`
	}{Secret: record.SetupSecret}
	if proof != nil && proof.Solution != "" {
		request.Challenge, request.Solution = &proof.Challenge.ID, &proof.Solution
	}
	var result session
	err := service.call(ctx, "/v1/accounts", "", request, &result)
	err = service.finishIssuance(ctx, record, result, err)
	failure, ok := errors.AsType[*fault](err)
	if !ok || failure.Kind != "verification" {
		return nil, err
	}
	challenge := failure.Challenge
	if !service.acceptsRegistrationPrompt(challenge, proof) {
		return nil, Rejected.failure(errInvalidRegistrationChallenge)
	}
	if err := service.saveProof(ctx, record, &Proof{Challenge: challenge}); err != nil {
		if proof != nil && proof.Challenge.Mode == emailChallenge && describeStorageFailure(err).Kind != "" {
			return nil, Rejected.failure(errors.Join(service.verificationResult(proof.Challenge, challenge), err))
		}
		return nil, Rejected.failure(err)
	}
	if service.config.Diagnostics.Enabled() {
		fields := diagnostics.Fields{
			"challenge_id": diagnostics.Text(challenge.ID),
			"mode":         diagnostics.Text(challenge.Mode),
		}
		if challenge.ExpiresAt > 0 {
			timestampField(fields, "expires_at", time.Unix(int64(challenge.ExpiresAt), 0))
		}
		service.emitDiagnostic("account_registration_challenge_received", fields)
	}
	return &challenge, nil
}

func (service *Service) installRegistration(ctx context.Context, record Record, result session) error {
	err := service.install(ctx, record, result, sessionRegistration)
	if remoteOutcome(err) == Confirmed && describeStorageFailure(err).Kind != "" {
		service.setIssuance(record, issuanceAwaitingSave)
	}
	return err
}

func (service *Service) setIssuance(previous Record, next issuanceState) {
	service.mu.Lock()
	defer service.mu.Unlock()
	if !sameIdentity(previous, service.record) || previous.registrationChallenge() != service.record.registrationChallenge() {
		return
	}
	// A confirmed issuance consumes the proof. Retire it and publish the
	// lookup together so observers never offer a second verification.
	if next == issuanceAwaitingSave && previous.Proof != nil {
		service.retainVerificationLocked(previous, retireVerification(previous))
	}
	if service.workflow.issuance != next {
		service.workflow.issuance = next
		service.notifyLocked()
	}
}

func (service *Service) acceptsRegistrationPrompt(challenge Challenge, submitted *Proof) bool {
	if challenge.Mode == emailChallenge && challenge.ID != "" {
		// Only the email endpoint issues a code. A registration reply can echo that
		// challenge, even if its original deadline has passed on the local clock.
		return submitted != nil && submitted.Solution != "" && challenge == submitted.Challenge
	}
	return (challenge.ValidWork() || challenge.Mode == emailChallenge && challenge.Bits == 0 && challenge.DeliveryRevision == 0) &&
		service.acceptsChallengeExpiry(challenge.ExpiresAt)
}

// The authority stamps expiry with its own clock, which can run ahead of the client.
func (service *Service) acceptsChallengeExpiry(expiresAt uint64) bool {
	now := uint64(service.config.Now().Unix())
	return expiresAt > now && expiresAt <= now+uint64(authorityChallengeLifetime/time.Second)+serviceauthority.ClockSkew
}

func (service *Service) emitRegistrationFailed(challengeID string, err error) {
	if !service.config.Diagnostics.Enabled() {
		return
	}
	fields := diagnostics.Fields{}
	describeCommandFailure(err).AddDiagnosticFields(fields)
	if challengeID != "" {
		fields["challenge_id"] = diagnostics.Text(challengeID)
	}
	service.emitDiagnostic("account_registration_failed", fields)
}

func (service *Service) emitRegistrationVerifying(challenge Challenge) {
	if !service.config.Diagnostics.Enabled() {
		return
	}
	service.emitDiagnostic("account_registration_verifying", diagnostics.Fields{
		"challenge_id": diagnostics.Text(challenge.ID),
		"bits":         diagnostics.Uint(uint64(challenge.Bits)),
	})
}

func (service *Service) emitRegistrationSubmitting(challengeID string) {
	if !service.config.Diagnostics.Enabled() {
		return
	}
	service.emitDiagnostic("account_registration_submitting", diagnostics.Fields{
		"challenge_id": diagnostics.Text(challengeID),
	})
}
