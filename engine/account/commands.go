package account

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"

	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/serviceauthority"
)

var (
	errEmailCodeRejected = errors.New("verification code is invalid or expired; request a new verification email")
	// errEmailCodeIncorrect reports a mistyped code whose still-live challenge the authority returned for another attempt.
	errEmailCodeIncorrect = errors.New("verification code is incorrect; check it and try again")
)

func (service *Service) Login(ctx context.Context, username, password string) (err error) {
	var previous Record
	defer func() { err = CommandLogin.bindFailure(previous, err) }()
	if service == nil {
		return ErrNotConfigured
	}
	canonical, err := serviceauthority.NormalizeUsername(username)
	if err != nil {
		return &fault{Kind: "invalid"}
	}
	if !serviceauthority.ValidLoginPassword(password) {
		return errInvalidLogin
	}
	if err := service.lockOperation(ctx); err != nil {
		return err
	}
	defer func() { <-service.operation }()
	previous, err = service.syncSelection(ctx, service.load, nil)
	if err != nil {
		return err
	}
	verifier, err := serviceauthority.DerivePasswordVerifier(serviceauthority.PasswordRoleAccount, canonical, password)
	if err != nil {
		return &fault{Kind: "invalid"}
	}
	var result session
	if err := service.call(ctx, "/v1/accounts/login", "", struct {
		Username         string `json:"username"`
		PasswordVerifier string `json:"password_verifier"`
	}{canonical, verifier}, &result); err != nil {
		// Only login authenticates a password. The other endpoints use the saved device credential.
		if remote, ok := errors.AsType[*fault](err); ok && remote.Kind == "denied" && remote.Reason == denialCredentials {
			return fmt.Errorf("%w: %w", errInvalidLogin, err)
		}
		return err
	}
	return service.install(ctx, previous, result, sessionLogin)
}

// Resolve the credential from the shared store because another process may have
// switched accounts while the caller was preparing the edit.
func (service *Service) editAccount(ctx context.Context, accountID string, operation Operation, submit func(Record) error) (err error) {
	var record Record
	defer func() { err = operation.bindFailure(record, err) }()
	if service == nil {
		return ErrNotConfigured
	}
	if err := service.lockOperation(ctx); err != nil {
		return err
	}
	defer func() { <-service.operation }()
	record, err = service.syncSelection(ctx, service.load, nil)
	if err != nil {
		return err
	}
	if record.Credential == nil || base64.RawURLEncoding.EncodeToString(record.Credential.Account[:]) != accountID {
		return ErrSuperseded
	}
	return submit(record)
}

func (service *Service) SetPassword(ctx context.Context, accountID, username, password string) error {
	return service.editAccount(ctx, accountID, CommandPassword, func(record Record) error {
		canonical, err := serviceauthority.NormalizeUsername(username)
		if err != nil || !serviceauthority.ValidNewPassword(password) {
			return &fault{Kind: "invalid"}
		}
		verifier, err := serviceauthority.DerivePasswordVerifier(serviceauthority.PasswordRoleAccount, canonical, password)
		if err != nil {
			return &fault{Kind: "invalid"}
		}
		var result session
		if err := service.call(ctx, "/v1/accounts/password", record.Credential.Secret, struct {
			Username         string `json:"username"`
			PasswordVerifier string `json:"password_verifier"`
		}{canonical, verifier}, &result); err != nil {
			return err
		}
		err = service.install(ctx, record, result, sessionPassword)
		if remoteOutcome(err) == Confirmed {
			service.mu.Lock()
			if sameIdentity(service.record, record) {
				service.unsavedLoginAccount = accountID
				service.notifyLocked()
			}
			service.mu.Unlock()
		}
		return err
	})
}

func (service *Service) RequestEmail(ctx context.Context, email string) (err error) {
	var previous Record
	defer func() { err = CommandEmail.bindFailure(previous, err) }()
	if service == nil {
		return ErrNotConfigured
	}
	if err := service.lockOperation(ctx); err != nil {
		return err
	}
	defer func() { <-service.operation }()
	previous, err = service.syncSelection(ctx, service.initialize, nil)
	if err != nil {
		return err
	}
	if previous.Credential != nil {
		return errAlreadyRegistered
	}
	var challenge Challenge
	if err := service.callWithTimeout(ctx, "/v1/accounts/email", "", struct {
		Email        string `json:"email"`
		ClientSecret string `json:"client_secret"`
	}{Email: email, ClientSecret: previous.SetupSecret}, &challenge, EmailRequestTimeout); err != nil {
		return err
	}
	if !service.validEmailChallenge(challenge) {
		return Unconfirmed.failure(errInvalidRegistrationChallenge)
	}
	// Issuing the email replaces the authority's previous challenge.
	next := verification{proof: &Proof{Challenge: challenge}}
	if err := service.saveDelivery(ctx, previous, next); err != nil {
		return err
	}
	service.transitionPrompt(previous, challenge)
	return nil
}

// VerifyEmail completes registration with the authority before reporting success.
func (service *Service) VerifyEmail(ctx context.Context, code string) (err error) {
	var previous Record
	defer func() { err = CommandVerify.bindFailure(previous, err) }()
	if service == nil {
		return ErrNotConfigured
	}
	if err := service.lockOperation(ctx); err != nil {
		return err
	}
	defer func() { <-service.operation }()
	previous, err = service.syncSelection(ctx, service.load, nil)
	if err != nil {
		return err
	}
	if previous.Credential != nil {
		return errAlreadyRegistered
	}
	prompt := previous.registrationChallenge()
	if prompt.Mode == workChallenge {
		return errSetupChanged
	}
	if prompt.Mode != emailChallenge || prompt.ID == "" {
		return errEmailRequired
	}
	if len(code) == 0 || len(code) > 128 {
		return errInvalidCode
	}
	if err := service.prepareVerification(ctx, previous, prompt); err != nil {
		return err
	}
	// The setup secret makes retries idempotent, so the submitted email code
	// can stay in memory while we wait for the authority's decision.
	proof := *previous.Proof
	proof.Solution = code
	challenge, err := service.submitRegistration(ctx, previous, &proof)
	if canCheckOutcome(ctx, err) {
		err = service.checkVerification(ctx, previous, err)
	}
	if remoteOutcome(err) == Unconfirmed {
		service.setRegistrationLookup(previous, CheckRegistration)
	}
	if err != nil || challenge == nil {
		return err
	}
	if *challenge != proof.Challenge && service.config.Diagnostics.Enabled() {
		service.emitDiagnostic("account_email_verification_challenge_replaced", diagnostics.Fields{
			"challenge_id": diagnostics.Text(proof.Challenge.ID),
			"next_mode":    diagnostics.Text(challenge.Mode),
		})
	}
	service.setRegistrationLookup(previous, "")
	service.transitionPrompt(previous, *challenge)
	return Rejected.failure(service.verificationResult(proof.Challenge, *challenge))
}

// The authority promotes the setup secret to the credential on issuance.
// A missing ticket can race that commit. Keep the original uncertainty and
// challenge until a verified session or an explicit user action resolves it.
func (service *Service) checkVerification(ctx context.Context, previous Record, original error) error {
	reply, err := service.lookupTicket(ctx, previous, outcomeCheckTimeout)
	if err == nil {
		err = service.installRegistration(ctx, previous, reply)
	}
	confirmed := err == nil || remoteOutcome(err) == Confirmed
	service.emitOutcomeCheck("account_registration_check_completed", previous, confirmed, err)
	if !confirmed {
		return original
	}
	return err
}

func (service *Service) RevokeCredential(ctx context.Context, accountID string, credential [16]byte) error {
	return service.editAccount(ctx, accountID, CommandRevoke, func(previous Record) (err error) {
		self := credential == previous.Credential.ID
		if self {
			defer func() { err = CommandRevokeCurrent.bindFailure(previous, err) }()
		}
		var result struct{}
		if err := service.call(ctx, "/v1/accounts/credentials/revoke", previous.Credential.Secret,
			struct {
				Credential [16]byte `json:"credential"`
			}{credential}, &result); err != nil {
			if !self || !canCheckOutcome(ctx, err) || !service.checkRevocation(ctx, previous) {
				return err
			}
		}
		target := Record{Credential: &Credential{ID: credential, Account: previous.Credential.Account}}
		err = service.recordDenial(ctx, target, denialCredentialRevoked, func(current Record) (Record, error) {
			if current.Credential != nil && current.Credential.ID == credential {
				current.Denial = denialCredentialRevoked
			}
			return current, nil
		})
		return Confirmed.failure(err)
	})
}

// The caller's ticket cannot speak for a sibling. Even for this device
// a live ticket may precede the revocation, and an account block is distinct.
func (service *Service) checkRevocation(ctx context.Context, previous Record) bool {
	_, err := service.lookupTicket(ctx, previous, outcomeCheckTimeout)
	refusal, ok := errors.AsType[*fault](err)
	revoked := ok && remoteOutcome(err) == Rejected && refusal.code() == FailureCredentialRevoked
	service.emitOutcomeCheck("account_revocation_check_completed", previous, revoked, err)
	return revoked
}
