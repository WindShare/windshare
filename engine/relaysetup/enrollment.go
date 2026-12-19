package relaysetup

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/http/httptrace"
	"net/url"
	"sync/atomic"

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

func (run *workflow) resumeEnrollment(ctx context.Context, saved Snapshot, request Request, progress func(Progress)) (Result, error) {
	pending := saved.Pending
	if err := request.checkSavedConsole(pending.claimAuthority); err != nil {
		return Result{}, err
	}
	// Publish the takeover before sending anything. A failed original
	// dial may only release the still-exclusive requesting phase.
	if _, first := pending.phase.(requesting); first {
		adopted, err := run.checkpoint(ctx, pending, func(*PendingSetup) setupPhase { return replaying{} })
		if err != nil {
			return Result{}, err
		}
		saved = adopted
		run.dependencies.Log.Info("relay_enrollment_adopted", "operation_id", pending.OperationID)
	}
	return run.enroll(ctx, saved, ApprovalResumed, progress)
}

func (run *workflow) enroll(ctx context.Context, saved Snapshot, source ApprovalSource, progress func(Progress)) (result Result, resultErr error) {
	pending := saved.Pending
	defer func() {
		if errors.Is(resultErr, ErrExpired) {
			run.emit(progress, Progress{Stage: "expired", OperationID: pending.OperationID, EnrollmentID: pending.enrollment().ID})
			_, clearErr := run.clearPending(ctx, pending)
			resultErr = errors.Join(resultErr, clearErr)
		}
	}()
	if pending.enrollment().ID == "" {
		var err error
		saved, err = run.requestEnrollment(ctx, saved)
		if err != nil {
			return Result{}, err
		}
		pending = saved.Pending
	}
	if pending.phase.stage() == (installing{}).stage() {
		return run.confirm(ctx, saved, progress)
	}
	if run.dependencies.Now().UnixMilli() >= pending.enrollment().ExpiresAt {
		return Result{}, ErrExpired
	}
	claimed, err := run.awaitApproval(ctx, pending, source, progress)
	if err != nil {
		return Result{}, err
	}
	pending = claimed.Pending
	return run.confirm(ctx, claimed, progress)
}
func (run *workflow) confirm(ctx context.Context, saved Snapshot, progress func(Progress)) (Result, error) {
	pending := saved.Pending
	run.emit(progress, Progress{Stage: StageInstalling, OperationID: pending.OperationID, EnrollmentID: pending.enrollment().ID})
	var response struct{}
	for {
		current, err := run.dependencies.Store.Load()
		if err != nil {
			return Result{}, err
		}
		if _, err := pendingInstallation(current, pending); err != nil {
			run.dependencies.Log.Info("relay_installation_preflight_failed", "operation_id", pending.OperationID,
				"enrollment_id", pending.enrollment().ID, "reason", err)
			return Result{}, err
		}
		err = run.post(ctx, pending.claimAuthority, "/installed", claimant(pending), &response)
		if err == nil {
			break
		}
		stage, retryDelay, ok := transientFailure(err)
		if !ok {
			return Result{}, err
		}
		run.emit(progress, Progress{Stage: stage, OperationID: pending.OperationID, EnrollmentID: pending.enrollment().ID, RetryAfter: retryDelay})
		if err := run.dependencies.Wait(ctx, retryDelay); err != nil {
			return Result{}, err
		}
	}
	committed, err := run.dependencies.Store.Update(ctx, func(current *Snapshot) error {
		next, err := pendingInstallation(*current, pending)
		if err == nil {
			current.Config, current.Pending = next, nil
			current.ConsoleApprovals = current.ConsoleApprovals.With(pending.RelayURL, pending.ApprovedConsoleOrigin)
		}
		return err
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

func (run *workflow) requestEnrollment(ctx context.Context, saved Snapshot) (Snapshot, error) {
	pending := saved.Pending
	secret, err := base64.RawURLEncoding.DecodeString(pending.ClaimSecret)
	if err != nil || len(secret) != claimSecretBytes {
		return Snapshot{}, relayconfig.ErrConfig
	}
	digest := sha256.Sum256(secret)
	var response enrollmentResponse
	var dial enrollmentDial
	if err := run.post(dial.observe(ctx), pending.claimAuthority, "",
		map[string]string{"device_name": pending.DeviceName, "claim_digest": encode(digest[:])}, &response); err != nil {
		// A retry may follow a lost response. Even a certain pre-send failure
		// on this attempt says nothing about earlier delivery.
		if _, exclusive := pending.phase.(requesting); exclusive && dial.unsent(err) {
			_, clearErr := run.clearPending(ctx, pending)
			run.dependencies.Log.Info("relay_enrollment_unsent", "operation_id", pending.OperationID, "reason", err, "released", clearErr == nil)
			return Snapshot{}, errors.Join(err, clearErr)
		}
		return Snapshot{}, err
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
		return Snapshot{}, errors.New("invalid enrollment response")
	}
	return run.checkpoint(ctx, pending, func(*PendingSetup) setupPhase {
		return awaiting{Enrollment: approval}
	})
}

func credentialValue(value credentialResponse) credential {
	return credential(value)
}

// Only the transport can establish that it never acquired a connection.
// Missing trace hooks on an injected client are not evidence of non-delivery.
type enrollmentDial struct {
	started, connected atomic.Bool
}

func (dial *enrollmentDial) observe(ctx context.Context) context.Context {
	return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GetConn: func(string) { dial.started.Store(true) },
		GotConn: func(httptrace.GotConnInfo) { dial.connected.Store(true) },
	})
}

func (dial *enrollmentDial) unsent(err error) bool {
	if dial.connected.Load() {
		return false
	}
	transport, failed := errors.AsType[*transportError](err)
	return errors.Is(err, ErrPublicAddress) || (dial.started.Load() && failed && !transport.readingBody)
}
