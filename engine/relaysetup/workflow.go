package relaysetup

import (
	"context"
	"errors"
	"io"
	"time"

	"github.com/windshare/windshare/engine/relayconfig"
	"github.com/windshare/windshare/engine/relayprofile"
)

// workflow executes against one dependency set. Service owns admission and
// cancellation; a Run scopes transaction observation to its own workflow.
type workflow struct {
	dependencies Dependencies
}

func (run *workflow) logIsolated(issues []RecordIssue, operationID string) {
	for _, issue := range issues {
		run.dependencies.Log.Warn("relay_setup_record_isolated", "operation_id", operationID,
			"record", issue.Path, "reason", issue.Reason)
	}
}

func (run *workflow) emit(progress func(Progress), event Progress) {
	var source ApprovalSource
	var login LoginStatus
	if event.Approval != nil {
		source = event.Approval.Source
		if event.Approval.ServiceLogin != nil {
			login = event.Approval.ServiceLogin.Status
		}
	}
	run.dependencies.Log.Info("relay_setup", "stage", event.Stage, "operation_id", event.OperationID,
		"enrollment_id", event.EnrollmentID, "approval_source", source, "service_login", login, "retry_after", event.RetryAfter,
		"polling_change", event.PollingChange, "approval_limit_notice", event.ApprovalLimitNotice)
	if progress != nil {
		progress(event)
	}
}

var (
	errKeyAwaitingRevocation   = errors.New("this access key is pending revocation, choose a different key")
	errReplacingWithClaimedKey = errors.New("choose a different access key or finish pairing this device")
	errMissingReplacementKey   = errors.New("replacing a relay pairing requires an access key")
	errUnknownOperation        = errors.New("unknown relay setup operation")
	errGuestRequiresKeylessAdd = errors.New("guest access requires adding a relay without a key")
)

// IsUsageError reports whether err is a caller input or configuration usage
// failure that cannot succeed by retrying the unchanged setup request.
func IsUsageError(err error) bool {
	return errors.Is(err, ErrInvalidDeviceName) ||
		errors.Is(err, ErrDiscoveryQuery) ||
		errors.Is(err, errUnknownOperation) ||
		errors.Is(err, errMissingReplacementKey) ||
		errors.Is(err, errReplacingWithClaimedKey) ||
		errors.Is(err, errKeyAwaitingRevocation) ||
		errors.Is(err, errInvalidConsoleGrant) ||
		errors.Is(err, errGuestRequiresKeylessAdd) ||
		relayconfig.IsUsageError(err)
}

// validateSetupRequest checks static request invariants before acquiring
// service locks or matching saved pending checkpoints, so a malformed URL never
// masquerades as a different relay or mutates expired pending state.
func validateSetupRequest(request Request) error {
	if request.Operation != AddProfile && request.Operation != AuthorizeDevice {
		return errUnknownOperation
	}
	if request.Anonymous && (request.AccessKey != "" || request.Operation != AddProfile) {
		return errGuestRequiresKeylessAdd
	}
	if request.Replacement.target.OperationID != "" && request.AccessKey == "" {
		return errMissingReplacementKey
	}
	if request.AccessKey != "" {
		return relayconfig.ValidateRelayURL(request.URL)
	}
	_, err := discoveryBaseURL(request.URL)
	return err
}

func (run *workflow) execute(ctx context.Context, request Request, progress func(Progress)) (Result, error) {
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	saved, err := run.dependencies.Store.Load()
	if err != nil {
		return Result{}, err
	}
	if request.Replacement.target.OperationID != "" {
		return run.replacePairing(ctx, saved, request)
	}
	if pending := saved.PendingFor(request.URL); pending != nil {
		switch {
		case pending.validity(saved) == invalidatedByImport:
			// Only a new key can replace a retired pairing in the same commit.
			// Replaying a browser request must not silently start a new approval.
			if request.AccessKey == "" {
				return Result{}, run.retireInvalidated(ctx, pending, request)
			}
		case !request.Anonymous && pending.matches(request):
			return run.resumeEnrollment(ctx, pending, request, progress)
		default:
			saved, err = run.releaseForReplacement(ctx, saved, pending, request)
			if err != nil {
				return Result{}, err
			}
		}
	}
	if request.AccessKey != "" {
		profile := run.manualProfile(ctx, saved, request)
		return run.install(ctx, saved, profile, relayconfig.Config.ReplaceIdentity)
	}
	if work, ok := saved.revocationFor(request.URL); ok {
		if err := request.checkSavedConsole(work.claimAuthority); err != nil {
			return Result{}, err
		}
		if err := run.revoke(ctx, saved, work); err != nil {
			return Result{}, err
		}
		// A replay after cancellation must never launch a replacement approval.
		return Result{}, ErrSetupSuperseded
	}
	discovery, err := run.discover(ctx, request.URL)
	if err != nil {
		return Result{}, err
	}
	if request.Anonymous && discovery.Access != "open" {
		return Result{}, errors.New("relay does not permit guest access")
	}
	if discovery.needsEnrollment(request) {
		return run.startEnrollment(ctx, saved, request, discovery, progress)
	}
	candidate := relayprofile.Candidate{PublicURL: discovery.RelayURL, Node: discovery.Node, ConsoleURL: discovery.ConsoleURL, ManagedTurn: discovery.ManagedTurn, OfferedFrontend: discovery.OfferedFrontend}
	update := relayconfig.Config.RefreshMetadata
	if request.Anonymous {
		update = relayconfig.Config.ReplaceIdentity
	}
	return run.install(ctx, saved, candidate, update)
}

// A native owner's address-only setup must not silently become a guest
// installation just because the advertised console was rejected.
func (d discovery) needsEnrollment(request Request) bool {
	switch {
	case request.Anonymous:
		return false
	case request.Operation == AuthorizeDevice, request.TrustedConsoleOrigin != "", d.Access != "open":
		return true
	default:
		return d.Node.Platform == "native" && (d.ConsoleURL != "" || d.consoleErr != nil)
	}
}

// Reap interrupted approvals when adding a relay. An installation may
// already be active remotely, even after the original browser deadline.
func (s *Snapshot) expireApprovals(now time.Time) {
	for id, pending := range s.pairings {
		if phase, ok := pending.phase.(awaiting); ok && now.UnixMilli() >= phase.Enrollment.ExpiresAt {
			delete(s.pairings, id)
		}
	}
}

func (run *workflow) releaseForReplacement(ctx context.Context, saved Snapshot, pending *PendingSetup, request Request) (Snapshot, error) {
	// Interrupted approvals can expire with no client running. Reap them
	// before deciding whether an offline key import needs an explicit switch.
	if approval, ok := pending.phase.(awaiting); ok && run.dependencies.Now().UnixMilli() >= approval.Enrollment.ExpiresAt {
		saved, err := run.clearPending(ctx, pending)
		if err == nil {
			run.emit(nil, Progress{Stage: "expired", OperationID: pending.OperationID, EnrollmentID: approval.Enrollment.ID})
		}
		return saved, err
	}
	if request.AccessKey != "" {
		if validity := pending.validity(saved); validity != invalidatedByImport {
			return Snapshot{}, &SetupError{Recovery: Recovery{
				Action:          RecoveryReplace,
				RelayURL:        request.URL,
				SettingsChanged: validity == profileConflict,
				PairingReceipt:  pending.receipt(),
				revision:        saved.relayRevision(pending.RelayURL),
			}, cause: ErrPendingSetup}
		}
	}
	if !request.Anonymous || !pending.matches(request) || !pending.GuestAvailable {
		return Snapshot{}, ErrPendingSetup
	}
	if err := run.cancelPending(ctx, pending); err != nil {
		return Snapshot{}, err
	}
	return run.dependencies.Store.Load()
}

func (run *workflow) manualProfile(ctx context.Context, saved Snapshot, request Request) relayprofile.Candidate {
	profile := saved.CredentialProfile(request.URL, request.AccessKey)
	// Manual credentials also work with offline relays. Discovery is public
	// and bounded so an unavailable console cannot prevent installation.
	const capabilityTimeout = 3 * time.Second
	probe, cancel := context.WithTimeout(ctx, capabilityTimeout)
	capability, err := run.discover(probe, request.URL)
	cancel()
	if err == nil {
		profile.Node = capability.Node
		profile.ManagedTurn = capability.ManagedTurn
		profile.ConsoleURL = capability.ConsoleURL
		profile.OfferedFrontend = capability.OfferedFrontend
	}
	return profile
}

func (run *workflow) startEnrollment(ctx context.Context, saved Snapshot, request Request, discovery discovery, progress func(Progress)) (Result, error) {
	if discovery.consoleErr != nil {
		return Result{}, discovery.consoleErr
	}
	if discovery.ConsoleURL == "" {
		if discovery.Access == nativeKeyAccess {
			return Result{}, ErrLocalCredentialRequired
		}
		return Result{}, errors.New("this relay does not support device pairing")
	}
	if err := ValidateDeviceName(request.DeviceName); err != nil {
		return Result{}, err
	}
	secret := make([]byte, claimSecretBytes)
	if _, err := io.ReadFull(run.dependencies.Random, secret); err != nil {
		return Result{}, err
	}
	operation := make([]byte, operationIDBytes)
	if _, err := io.ReadFull(run.dependencies.Random, operation); err != nil {
		return Result{}, err
	}
	pending := &PendingSetup{
		RelayRevision: saved.relayRevision(discovery.RelayURL), OperationID: encode(operation), Node: discovery.Node, GuestAvailable: discovery.Access == "open" && request.Operation == AddProfile, PublicRelay: discovery.PublicRelay,
		RelayConstraint: discovery.relayConstraint, RelayURL: discovery.RelayURL, ConsoleURL: discovery.ConsoleURL, ManagedTurn: discovery.ManagedTurn, OfferedFrontend: discovery.OfferedFrontend,
		AccountLoginPage: discovery.AccountLoginPage, DeviceName: request.DeviceName, ClaimSecret: encode(secret), Operation: request.Operation, phase: requesting{}}

	// Check capacity before asking the user to approve a new destination.
	if _, err := saved.ReplaceIdentity(pending.profile("")); err != nil {
		return Result{}, err
	}
	// Wait outside the store transaction. The revision check below fences a
	// concurrent config edit while the user reviews the destination.
	if err := run.authorizeConsole(ctx, saved, pending, request); err != nil {
		return Result{}, err
	}
	// Persist the claimant before the first POST so a lost response can recover by digest.
	_, err := run.dependencies.Store.Update(ctx, func(current *Snapshot) error {
		if current.PendingFor(pending.RelayURL) != nil {
			return ErrPendingSetup
		}
		if work, exists := current.revocationFor(pending.RelayURL); exists {
			return work.failure(ErrSetupSuperseded)
		}
		if _, exists := current.revocations[pending.OperationID]; exists || current.pairings[pending.OperationID] != nil {
			return ErrSetupSuperseded
		}
		if current.SettingsRevision() != saved.SettingsRevision() || current.importID != saved.importID {
			return errSettingsChangedBeforePending
		}
		current.expireApprovals(run.dependencies.Now())
		current.trackPairing(pending)
		return nil
	})
	if err != nil {
		return Result{}, err
	}
	return run.enroll(ctx, pending, ApprovalNew, progress)
}
