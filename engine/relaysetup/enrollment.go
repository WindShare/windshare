package relaysetup

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/url"

	"github.com/windshare/windshare/core/networkendpoint"
	"github.com/windshare/windshare/engine/internal/task"
	"github.com/windshare/windshare/engine/relayconfig"
	"github.com/windshare/windshare/engine/relayprofile"
)

type enrollmentResponse struct {
	ID                string `json:"enrollment_id"`
	UserCode          string `json:"user_code"`
	VerificationURL   string `json:"verification_uri_complete"`
	ExpiresAt         int64  `json:"expires_at"`
	IntervalMS        int64  `json:"interval_ms"`
	AccountInvitation string `json:"account_invitation,omitempty"`
}

type credentialResponse struct {
	Role      relayprofile.CredentialRole `json:"role"`
	AccessKey string                      `json:"access_key"`
	ID        string                      `json:"credential_id"`
}

func encode(bytes []byte) string { return base64.RawURLEncoding.EncodeToString(bytes) }
func (authority claimAuthority) claimant(enrollmentID string) map[string]string {
	return map[string]string{"enrollment_id": enrollmentID, "claim_secret": authority.ClaimSecret}
}

var errGuestSelected = errors.New("guest access selected during approval")

// Only /installed can activate a key. Losing an earlier step costs at most
// another approval, so no browser codes or invitations need to survive exit.
func (run *Service) enroll(ctx context.Context, pending *browserPairing, cleanup *pairingCleanup, progress func(Progress)) (Result, error) {
	if err := run.requestEnrollment(ctx, pending); err != nil {
		return Result{}, err
	}
	return run.finishApproval(ctx, pending, cleanup, progress)
}

func (run *Service) finishApproval(ctx context.Context, pending *browserPairing, cleanup *pairingCleanup, progress func(Progress)) (Result, error) {
	claimed, err := run.awaitApproval(ctx, pending, progress)
	if err != nil {
		if errors.Is(err, ErrExpired) {
			run.emit(progress, Progress{Stage: "expired", OperationID: pending.OperationID, EnrollmentID: pending.Enrollment.ID})
		} else if ctx.Err() != nil || errors.Is(err, ErrSettingsChanged) || errors.Is(err, errGuestSelected) {
			run.dismiss(pending)
		}
		return Result{}, err
	}
	return run.confirm(ctx, claimed, cleanup, progress)
}

func (run *Service) confirm(ctx context.Context, pending *installationRecord, cleanup *pairingCleanup, progress func(Progress)) (result Result, resultErr error) {
	// Derive recovery options from the snapshot that blocked activation or
	// commit. A later read could describe a different edit or a new pairing.
	observed := pending.RelayRevision
	prepare := func(current Snapshot) (relayconfig.Config, error) {
		if !pending.owns(current.installations[pending.OperationID]) {
			return relayconfig.Config{}, ErrSetupSuperseded
		}
		observed = current.relayRevision(pending.RelayURL)
		if pending.disposition(observed) != CanResume {
			return relayconfig.Config{}, ErrSettingsChanged
		}
		return current.ReplaceIdentity(pending.profile(pending.Credential))
	}

	// A lost reply may leave a live key. A configuration conflict blocks
	// publication without withdrawing the user's approval.
	defer func() {
		if resultErr == nil {
			return
		}
		result.activationAttempt = pending.attempt()
		if errors.Is(resultErr, relayconfig.ErrCommitUnknown) {
			return
		}
		// A share can stop while its relay is being configured. Only a
		// cancellation directed at pairing withdraws the user's approval.
		cause := context.Cause(ctx)
		invalid := errors.Is(resultErr, ErrExpired) || errors.Is(resultErr, ErrDenied)
		if invalid || errors.Is(cause, task.ErrUserCancelled) {
			local, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
			defer cancel()
			if err := run.abandon(local, pending, cleanup); err != nil {
				resultErr = errors.Join(resultErr, err)
			}
			return
		}
		if !errors.Is(resultErr, ErrSetupSuperseded) {
			run.dependencies.Log.Info("relay_installation_interrupted", "operation_id", pending.OperationID, "generation", pending.Generation, "cause", cause, "reason", resultErr)
			resultErr = pending.options(observed).interrupted(resultErr)
		}
	}()

	run.emit(progress, Progress{Stage: StageInstalling, OperationID: pending.OperationID, EnrollmentID: pending.EnrollmentID})
	var response struct{}
	plan := pollPlan{phase: installationPoll, operationID: pending.OperationID, enrollmentID: pending.EnrollmentID,
		deadline: run.dependencies.Now().Add(installationRecoveryWindow)}
	activate := func(attempt context.Context) error {
		current, err := run.dependencies.Store.Load()
		if err != nil {
			return err
		}
		if _, err := prepare(current); err != nil {
			run.dependencies.Log.Info("relay_installation_preflight_failed", "operation_id", pending.OperationID,
				"enrollment_id", pending.EnrollmentID, "reason", err)
			return err
		}
		return run.post(attempt, pending.claimAuthority, "/installed", pending.claimant(pending.EnrollmentID), &response)
	}
	err := run.poll(ctx, plan, progress, func(attempt context.Context) error {
		err := activate(attempt)
		if !cleanup.retryActivation(attempt, err) {
			return err
		}
		run.dependencies.Log.Info("relay_installation_retry_after_revocation", "operation_id", pending.OperationID, "reason", err)
		return activate(attempt)
	})
	if err != nil {
		return Result{}, err
	}
	committed, err := run.dependencies.Store.Update(ctx, func(current *Snapshot) error {
		next, err := prepare(*current)
		if err != nil {
			return err
		}
		current.Config = next
		delete(current.installations, pending.OperationID)
		current.ConsoleApprovals = current.ConsoleApprovals.With(pending.RelayURL, pending.ApprovedConsoleOrigin)
		if pending.Credential.Role == relayprofile.Owner {
			current.observePublicRelay(pending.Node.NodeKey, pending.PublicRelay)
		}
		return nil
	})
	if err != nil && !errors.Is(err, relayconfig.ErrCommitPending) {
		run.dependencies.Log.Info("relay_installation_commit_failed", "operation_id", pending.OperationID,
			"enrollment_id", pending.EnrollmentID, "credential_id", pending.Credential.ID, "reason", err)
		return Result{}, err
	}
	run.emit(progress, Progress{Stage: "installed", OperationID: pending.OperationID, EnrollmentID: pending.EnrollmentID})
	run.dependencies.Log.Info("relay_configuration_installed", "operation_id", pending.OperationID,
		"enrollment_id", pending.EnrollmentID, "credential_id", pending.Credential.ID, "relay_url", networkendpoint.DisplayRelayAddress(pending.RelayURL))
	return installationResult(committed.Config, pending.RelayURL, pending.Credential.ID), nil
}

func (run *Service) requestEnrollment(ctx context.Context, pending *browserPairing) error {
	secret, err := base64.RawURLEncoding.DecodeString(pending.ClaimSecret)
	if err != nil || len(secret) != claimSecretBytes {
		return relayconfig.ErrConfig
	}
	digest := sha256.Sum256(secret)
	var response enrollmentResponse
	if err := run.post(ctx, pending.claimAuthority, "",
		map[string]string{"device_name": pending.DeviceName, "claim_digest": encode(digest[:])}, &response); err != nil {
		return err
	}
	approval := enrollment{
		ID: response.ID, UserCode: response.UserCode, VerificationURL: response.VerificationURL,
		ExpiresAt: response.ExpiresAt, IntervalMS: response.IntervalMS,
	}
	if response.AccountInvitation != "" || pending.AccountLoginPage != "" {
		approval.Account = &accountOffer{}
		if _, err := pending.serviceLogin(response.AccountInvitation); err != nil {
			run.dependencies.Log.Warn("relay_account_invitation_ignored", "operation_id", pending.OperationID, "reason", err)
		} else {
			approval.Account.Invitation = response.AccountInvitation
		}
	}
	console, _ := url.Parse(pending.ConsoleURL)
	if !validEnrollment(approval, console) || approval.ExpiresAt <= run.dependencies.Now().UnixMilli() {
		return errors.New("invalid enrollment response")
	}
	pending.Enrollment = approval
	return nil
}
