package relaysetup

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/url"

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
func claimant(pending *PendingSetup) map[string]string {
	return map[string]string{"enrollment_id": pending.enrollment().ID, "claim_secret": pending.ClaimSecret}
}

func (run *workflow) resumeEnrollment(ctx context.Context, pending *PendingSetup, request Request, progress func(Progress)) (Result, error) {
	if err := request.checkSavedConsole(pending.claimAuthority); err != nil {
		return Result{}, err
	}
	// Transfer cleanup authority before sending. Even a retry of an unclaimed
	// request could reach the console while the original dial is failing.
	saved, err := run.dependencies.Store.Update(ctx, func(current *Snapshot) error {
		if err := ownsPhase(*current, pending); err != nil {
			return err
		}
		next := *current.pairings[pending.OperationID]
		if next.validity(*current) == invalidatedByImport {
			return errSettingsChangedWhilePending
		}
		next.ResumeCount++
		if next.ResumeCount == 0 {
			return ErrDamagedSetup
		}
		current.trackPairing(&next)
		return nil
	})
	if err != nil {
		return Result{}, err
	}
	pending = saved.pairings[pending.OperationID]
	run.dependencies.Log.Info("relay_enrollment_resumed", "operation_id", pending.OperationID,
		"resume_count", pending.ResumeCount, "phase", pending.phase.stage())
	// Acquire the receipt before rejecting a reversible profile conflict so
	// callers keep RecoveryCancel cleanup authority instead of falling back to
	// RecoveryBlocked, while stopping before remote requests or progress flashes.
	if pending.validity(saved) == profileConflict && !run.expiredApproval(pending) {
		run.dependencies.Log.Info("relay_setup_settings_changed", "operation_id", pending.OperationID,
			"enrollment_id", pending.enrollment().ID, "phase", pending.phase.stage())
		return Result{Pairing: pending.receipt()}, errSettingsChangedWhilePending
	}
	return run.enroll(ctx, pending, ApprovalResumed, progress)
}

func (run *workflow) expiredApproval(pending *PendingSetup) bool {
	approval, ok := pending.phase.(awaiting)
	return ok && run.dependencies.Now().UnixMilli() >= approval.Enrollment.ExpiresAt
}

func (run *workflow) enroll(ctx context.Context, pending *PendingSetup, source ApprovalSource, progress func(Progress)) (Result, error) {
	// Only a committed creation or resume reaches this point. Later checkpoints
	// may already reflect another client's acquisition of the same enrollment.
	result, err := run.advanceEnrollment(ctx, pending, source, progress)
	result.Pairing = pending.receipt()
	return result, err
}

func (run *workflow) advanceEnrollment(ctx context.Context, pending *PendingSetup, source ApprovalSource, progress func(Progress)) (result Result, resultErr error) {
	if _, ok := pending.phase.(requesting); ok {
		var err error
		pending, err = run.requestEnrollment(ctx, pending)
		if err != nil {
			return Result{}, err
		}
	}
	// Until an enrollment ID is recorded, another request can still supply a valid response.
	defer func() {
		if errors.Is(resultErr, ErrExpired) {
			run.emit(progress, Progress{Stage: "expired", OperationID: pending.OperationID, EnrollmentID: pending.enrollment().ID})
			_, clearErr := run.clearPending(ctx, pending)
			resultErr = errors.Join(resultErr, clearErr)
		}
	}()
	if pending.phase.stage() == (installing{}).stage() {
		return run.confirm(ctx, pending, progress)
	}
	if run.expiredApproval(pending) {
		return Result{}, ErrExpired
	}
	claimed, err := run.awaitApproval(ctx, pending, source, progress)
	if err != nil {
		return Result{}, err
	}
	pending = claimed
	return run.confirm(ctx, claimed, progress)
}
func (run *workflow) confirm(ctx context.Context, pending *PendingSetup, progress func(Progress)) (Result, error) {
	run.emit(progress, Progress{Stage: StageInstalling, OperationID: pending.OperationID, EnrollmentID: pending.enrollment().ID})
	var response struct{}
	err := run.poll(ctx, pending, progress, func(attempt context.Context) error {
		current, err := run.dependencies.Store.Load()
		if err != nil {
			return err
		}
		if _, err := pendingInstallation(current, pending); err != nil {
			run.dependencies.Log.Info("relay_installation_preflight_failed", "operation_id", pending.OperationID,
				"enrollment_id", pending.enrollment().ID, "reason", err)
			return err
		}
		return run.post(attempt, pending.claimAuthority, "/installed", claimant(pending), &response)
	})
	if err != nil {
		return Result{}, err
	}
	committed, err := run.dependencies.Store.Update(ctx, func(current *Snapshot) error {
		next, err := pendingInstallation(*current, pending)
		if err != nil {
			return err
		}
		current.Config = next
		delete(current.pairings, pending.OperationID)
		current.ConsoleApprovals = current.ConsoleApprovals.With(pending.RelayURL, pending.ApprovedConsoleOrigin)
		if pending.credential().Role == relayprofile.Owner {
			current.observePublicRelay(pending.Node.NodeKey, pending.PublicRelay)
		}
		return nil
	})
	if err != nil {
		run.dependencies.Log.Info("relay_installation_commit_failed", "operation_id", pending.OperationID,
			"enrollment_id", pending.enrollment().ID, "credential_id", pending.credential().ID, "reason", err)
		return Result{}, err
	}
	run.emit(progress, Progress{Stage: "installed", OperationID: pending.OperationID, EnrollmentID: pending.enrollment().ID})
	run.dependencies.Log.Info("relay_configuration_installed", "operation_id", pending.OperationID,
		"enrollment_id", pending.enrollment().ID, "credential_id", pending.credential().ID, "relay_url", pending.RelayURL)
	return installationResult(committed.Config, pending.RelayURL, pending.credential().ID), nil
}

const (
	releaseDispositionUnsent                 = "unsent"
	releaseDispositionRejectedBeforeCreation = "rejected_before_creation"
)

func uncreatedEnrollmentDisposition(err error) (string, bool) {
	switch {
	case definitelyUnsent(err):
		return releaseDispositionUnsent, true
	case enrollmentRejectedBeforeCreation(err):
		return releaseDispositionRejectedBeforeCreation, true
	default:
		return "", false
	}
}

func (run *workflow) requestEnrollment(ctx context.Context, pending *PendingSetup) (*PendingSetup, error) {
	secret, err := base64.RawURLEncoding.DecodeString(pending.ClaimSecret)
	if err != nil || len(secret) != claimSecretBytes {
		return nil, relayconfig.ErrConfig
	}
	digest := sha256.Sum256(secret)
	var response enrollmentResponse
	if err := run.post(ctx, pending.claimAuthority, "",
		map[string]string{"device_name": pending.DeviceName, "claim_digest": encode(digest[:])}, &response); err != nil {
		disposition, uncreated := uncreatedEnrollmentDisposition(err)
		if !uncreated || !pending.isInitialRequest() {
			return nil, err
		}
		released, clearErr := run.releaseUncreated(ctx, pending)
		logFailure(run.dependencies.Log, "relay_enrollment_released", err,
			"operation_id", pending.OperationID, "disposition", disposition, "reason", err, "released", released)
		return nil, errors.Join(err, clearErr)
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
		return nil, errors.New("invalid enrollment response")
	}
	return run.checkpoint(ctx, pending, func(*PendingSetup) setupPhase {
		return awaiting{Enrollment: approval}
	})
}

func credentialValue(value credentialResponse) credential {
	return credential(value)
}
