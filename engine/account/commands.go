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

func (service *Service) Login(ctx context.Context, username, password string) error {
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
	previous, err := service.load(ctx)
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
func (service *Service) editAccount(ctx context.Context, accountID string, operation commandKind, submit func(Record) error) error {
	if service == nil {
		return ErrNotConfigured
	}
	if err := service.lockOperation(ctx); err != nil {
		return err
	}
	defer func() { <-service.operation }()
	record, err := service.load(ctx)
	if err != nil {
		return err
	}
	if record.Credential == nil || base64.RawURLEncoding.EncodeToString(record.Credential.Account[:]) != accountID {
		return ErrSuperseded
	}
	return operation.bindFailure(record, submit(record))
}

func (service *Service) SetPassword(ctx context.Context, accountID, username, password string) error {
	return service.editAccount(ctx, accountID, commandPassword, func(record Record) error {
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
			return mutationFailure(err)
		}
		err = service.install(ctx, record, result, sessionPassword)
		if change, ok := errors.AsType[*changeError](err); ok && change.outcome == PasswordChanged {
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

func (service *Service) RequestEmail(ctx context.Context, email string) error {
	if service == nil {
		return ErrNotConfigured
	}
	if err := service.lockOperation(ctx); err != nil {
		return err
	}
	defer func() { <-service.operation }()
	previous, err := service.syncSelection(ctx, service.initialize, nil)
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
		return mutationFailure(err)
	}
	if !service.validEmailChallenge(challenge) {
		return mutationFailure(errInvalidRegistrationChallenge)
	}
	// Issuing the email replaces the authority's previous challenge.
	if err := service.updateProof(ctx, previous, func(*Proof) (*Proof, error) {
		return &Proof{Challenge: challenge}, nil
	}); err != nil {
		return afterConfirmation(VerificationSent, err)
	}
	service.transition(previous, EmailRequired, Failure{}, time.Time{})
	return nil
}

// VerifyEmail completes registration with the authority before reporting success.
func (service *Service) VerifyEmail(ctx context.Context, code string) error {
	if service == nil {
		return ErrNotConfigured
	}
	if err := service.lockOperation(ctx); err != nil {
		return err
	}
	defer func() { <-service.operation }()
	previous, err := service.load(ctx)
	if err != nil {
		return err
	}
	if previous.Credential != nil {
		return errAlreadyRegistered
	}
	if previous.Proof == nil || previous.Proof.Challenge.Mode != "email" || previous.Proof.Challenge.ID == "" {
		return errEmailRequired
	}
	if len(code) == 0 || len(code) > 128 {
		return errInvalidCode
	}
	// The setup secret makes retries idempotent, so the submitted email code
	// can stay in memory while we wait for the authority's decision.
	proof := *previous.Proof
	proof.Solution = code
	challenge, err := service.submitRegistration(ctx, previous, &proof)
	if err != nil || challenge == nil {
		return err
	}
	if *challenge != proof.Challenge && service.config.Diagnostics.Enabled() {
		service.emitDiagnostic("account_email_verification_challenge_replaced", diagnostics.Fields{
			"challenge_id": diagnostics.Text(proof.Challenge.ID),
			"next_mode":    diagnostics.Text(challenge.Mode),
		})
	}
	service.transition(previous, challenge.requiredState(), Failure{}, time.Time{})
	if challenge.Mode == emailChallenge {
		// A reply can cross the locally visible deadline while the authority still accepts the code.
		if *challenge == proof.Challenge && challenge.hasEmailCode(service.config.Now()) {
			return errEmailCodeIncorrect
		}
		return errEmailCodeRejected
	}
	return errSetupChanged
}

func (service *Service) RevokeCredential(ctx context.Context, accountID string, credential [16]byte) error {
	return service.editAccount(ctx, accountID, commandRevoke, func(previous Record) error {
		var result struct{}
		if err := service.call(ctx, "/v1/accounts/credentials/revoke", previous.Credential.Secret,
			struct {
				Credential [16]byte `json:"credential"`
			}{credential}, &result); err != nil {
			return mutationFailure(err)
		}
		target := Record{Credential: &Credential{ID: credential, Account: previous.Credential.Account}}
		err := service.recordDenial(ctx, target, denialCredentialRevoked, func(current Record) (Record, error) {
			if current.Credential != nil && current.Credential.ID == credential {
				current.Denial = denialCredentialRevoked
			}
			return current, nil
		})
		return afterConfirmation(CredentialRevoked, err)
	})
}
