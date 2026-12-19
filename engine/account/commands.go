package account

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"time"

	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/serviceauthority"
)

var (
	errEmailCodeRejected = errors.New("verification code is invalid or expired; request a new verification email")
	// errEmailCodeIncorrect reports a mistyped code whose still-live challenge the authority returned for another attempt.
	errEmailCodeIncorrect = errors.New("verification code is incorrect; check it and try again")
)

// Resolve the credential from the shared store because another process may have
// switched accounts while the caller was preparing the edit.
func (service *Service) editAccount(ctx context.Context, accountID string, operation Operation, submit func(context.Context, Record) error) (err error) {
	var record Record
	ctx = service.commandContext(ctx, operation)
	defer func() { err = service.finishCommand(ctx, operation, record, err) }()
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
	return submit(ctx, record)
}

// Only a refusal of the calling identity affects future shares. An edit can
// also be denied because a mailbox is taken or a target belongs to someone else.
func (service *Service) submitDeviceChange(ctx context.Context, record Record, route string, input, output any, timeout time.Duration) error {
	err := service.callWithTimeout(ctx, route, record.Credential.Secret, input, output, timeout)
	if refusal := authorityDenial(err); refusal != nil && refusal.code() != FailureDenied {
		return service.applyDenial(ctx, record, refusal)
	}
	return err
}

func (service *Service) Login(ctx context.Context, username, password string) (err error) {
	var previous Record
	ctx = service.commandContext(ctx, CommandLogin)
	defer func() { err = service.finishCommand(ctx, CommandLogin, previous, err) }()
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

func (service *Service) SetPassword(ctx context.Context, accountID, username, password string) error {
	return service.editAccount(ctx, accountID, CommandPassword, func(ctx context.Context, record Record) error {
		canonical, err := serviceauthority.NormalizeUsername(username)
		if err != nil || !serviceauthority.ValidNewPassword(password) {
			return &fault{Kind: "invalid"}
		}
		verifier, err := serviceauthority.DerivePasswordVerifier(serviceauthority.PasswordRoleAccount, canonical, password)
		if err != nil {
			return &fault{Kind: "invalid"}
		}
		var result session
		if err := service.submitDeviceChange(ctx, record, "/v1/accounts/password", struct {
			Username         string `json:"username"`
			PasswordVerifier string `json:"password_verifier"`
		}{canonical, verifier}, &result, RequestTimeout); err != nil {
			return err
		}
		if result.Username != canonical {
			return Unconfirmed.failure(serviceauthority.ErrFormat)
		}
		err = service.install(ctx, record, result, sessionPassword)
		if remoteOutcome(err) == Confirmed && !writeApplied(err) {
			service.retainConfirmedUsername(ctx, record, result.Username)
		}
		return err
	})
}

// A reload can publish a different login while the edit is in flight. Keep
// only the confirmed name for display, never the unsaved session or password.
func (service *Service) retainConfirmedUsername(ctx context.Context, previous Record, username string) {
	service.mu.Lock()
	defer service.mu.Unlock()
	retained := service.record.sameStoredLogin(previous)
	if retained {
		service.workflow.confirmedUsername = username
		service.notifyLocked()
	}
	if service.config.Diagnostics.Enabled() {
		fields := diagnostics.Fields{"retained": diagnostics.Bool(retained)}
		credentialFields(fields, previous.Credential)
		service.emitCommandEvent(ctx, "account_username_retention", fields)
	}
}

// RequestEmail returns the effective operation. An issued setup resumes its
// original account without delivering mail to the newly supplied address.
func (service *Service) RequestEmail(ctx context.Context, email string) (op Operation, err error) {
	var previous Record
	ctx = service.commandContext(ctx, CommandEmail)
	defer func() { err = service.finishCommand(ctx, op, previous, err) }()
	if service == nil {
		return CommandEmail, ErrNotConfigured
	}
	if err := service.lockOperation(ctx); err != nil {
		return CommandEmail, err
	}
	defer func() { <-service.operation }()
	previous, err = service.syncSelection(ctx, service.initialize, nil)
	if err != nil {
		return CommandEmail, err
	}
	if previous.Credential != nil {
		return CommandEmail, errAlreadyRegistered
	}
	if !previous.allowsRegistrationEmail() {
		return CommandEmail, &fault{Kind: "denied", Reason: previous.Denial}
	}
	if err := service.prepareDelivery(ctx, previous, replaceDelivery); err != nil {
		return CommandEmail, err
	}
	var challenge Challenge
	err = service.callWithTimeout(ctx, registrationEmailPath, "", struct {
		Email        string `json:"email"`
		ClientSecret string `json:"client_secret"`
	}{Email: email, ClientSecret: previous.SetupSecret}, &challenge, EmailRequestTimeout)
	if errors.Is(err, errRegistrationIssued) {
		// Keep the original setup and operation lock through the lookup. A late
		// reply cannot authorize a different selection or another email delivery.
		ctx = service.withRegistrationOrigin(ctx, previous)
		service.setIssuance(ctx, previous, issuanceNeedsCheck)
		return CommandResume, service.checkRegistration(ctx, previous)
	}
	if err != nil {
		// A refused send invalidates the address prompt, but says nothing
		// about an earlier delivery that can still recover the account.
		prompt := previous.registrationChallenge()
		if failure, ok := errors.AsType[*fault](err); ok && failure.code() == FailureEmailRegistrationDisabled &&
			prompt.Mode == emailChallenge && !prompt.HasEmailCode(service.config.Now()) {
			err = service.requireRegistrationRestart(ctx, previous, err)
		}
		return CommandEmail, err
	}
	next := verification{registration: &RegistrationStep{Challenge: challenge}}
	if err := service.saveDelivery(ctx, previous, next); err != nil {
		return CommandEmail, err
	}
	service.setIssuance(ctx, next.apply(previous), issuancePendingVerification)
	service.transitionRegistration(ctx, previous, next.registration)
	return CommandEmail, nil
}

// VerifyLatestEmailCode uses the latest local delivery for a one-shot CLI invocation.
func (service *Service) VerifyLatestEmailCode(ctx context.Context, code string) error {
	return service.verifyEmailCode(ctx, nil, code)
}

// VerifyEmailCodeForDelivery binds a long-lived editor's input to the mail it displayed.
func (service *Service) VerifyEmailCodeForDelivery(ctx context.Context, revision uint64, code string) error {
	return service.verifyEmailCode(ctx, &revision, code)
}

func (service *Service) verifyEmailCode(ctx context.Context, revision *uint64, code string) (err error) {
	var previous Record
	ctx = service.commandContext(ctx, CommandVerify)
	defer func() { err = service.finishCommand(ctx, CommandVerify, previous, err) }()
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
	if !previous.allowsRegistrationEmail() {
		return &fault{Kind: "denied", Reason: previous.Denial}
	}
	prompt := previous.registrationChallenge()
	if prompt.Mode == workChallenge || previous.Registration.awaitsApplication() {
		return errSetupChanged
	}
	if !prompt.IsDelivery() {
		return errEmailRequired
	}
	// Reuse the command's existing read. Applying an old answer to the new
	// challenge would consume one of the new delivery's limited attempts.
	if revision != nil && *revision != prompt.DeliveryRevision {
		if service.config.Diagnostics.Enabled() {
			service.emitCommandEvent(ctx, "account_verification_superseded", diagnostics.Fields{
				"expected_revision": diagnostics.Uint(*revision),
				"current_revision":  diagnostics.Uint(prompt.DeliveryRevision),
			})
		}
		return errSetupChanged
	}
	if len(code) == 0 || len(code) > 128 {
		return errInvalidCode
	}
	if err := service.prepareDelivery(ctx, previous, verifyDelivery); err != nil {
		return err
	}
	// The setup secret makes retries idempotent, so the submitted email code
	// can stay in memory while we wait for the authority's decision.
	next, err := service.submitRegistration(ctx, previous, registrationAnswer(prompt, code))
	err = service.resolveRegistration(ctx, previous, err)
	if err != nil || next == nil {
		return err
	}
	challenge := next.Challenge
	if challenge != prompt && service.config.Diagnostics.Enabled() {
		service.emitCommandEvent(ctx, "account_email_verification_challenge_replaced", diagnostics.Fields{
			"delivery_revision": diagnostics.Uint(prompt.DeliveryRevision),
			"next_mode":         diagnostics.Text(challenge.Mode),
		})
	}
	service.setIssuance(ctx, previous, issuancePendingVerification)
	service.transitionRegistration(ctx, previous, next)
	return Rejected.failure(service.verificationResult(prompt, challenge))
}

func (service *Service) RevokeCredential(ctx context.Context, accountID string, credential [16]byte) error {
	return service.editAccount(ctx, accountID, CommandRevoke, func(ctx context.Context, previous Record) (err error) {
		self := credential == previous.Credential.ID
		if self {
			defer func() { err = CommandRevokeCurrent.bindFailure(previous, err) }()
		}
		var result struct{}
		if err := service.submitDeviceChange(ctx, previous, "/v1/accounts/credentials/revoke",
			struct {
				Credential [16]byte `json:"credential"`
			}{credential}, &result, RequestTimeout); err != nil {
			if !self || !canCheckOutcome(ctx, err) || !service.checkRevocation(ctx, previous, err) {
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
func (service *Service) checkRevocation(ctx context.Context, previous Record, original error) bool {
	_, err := service.lookupTicket(ctx, previous, outcomeCheckTimeout)
	refusal := authorityDenial(err)
	revoked := refusal != nil && refusal.code() == FailureCredentialRevoked
	// Only a confirmed self-revocation is committed by the caller. Other
	// access refusals still apply, but cannot settle the submitted change.
	if refusal != nil && !revoked {
		err = service.applyDenial(ctx, previous, refusal)
	}
	service.emitOutcomeCheck(ctx, "account_revocation_check_completed", original, revoked, err)
	return revoked
}
