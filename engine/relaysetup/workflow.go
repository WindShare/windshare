package relaysetup

import (
	"context"
	"errors"
	"io"
	"time"

	"github.com/windshare/windshare/engine/internal/relaymount"
	"github.com/windshare/windshare/engine/relayconfig"
	"github.com/windshare/windshare/engine/relayprofile"
)

func (run *Service) emit(progress func(Progress), event Progress) {
	var login LoginStatus
	if event.Approval != nil {
		if event.Approval.ServiceLogin != nil {
			login = event.Approval.ServiceLogin.Status
		}
	}
	run.dependencies.Log.Info("relay_setup", "stage", event.Stage, "operation_id", event.OperationID,
		"enrollment_id", event.EnrollmentID, "service_login", login, "retry_after", event.RetryAfter,
		"polling_change", event.PollingChange, "approval_limit_notice", event.ApprovalLimitNotice)
	if progress != nil {
		progress(event)
	}
}

var (
	errKeyAwaitingRevocation   = errors.New("this access key is pending revocation, choose a different key")
	errUnknownOperation        = errors.New("unknown relay setup operation")
	errGuestRequiresKeylessAdd = errors.New("guest access requires adding a relay without a key")
)

// IsUsageError reports whether err is a caller input or configuration usage
// failure that cannot succeed by retrying the unchanged setup request.
func IsUsageError(err error) bool {
	return errors.Is(err, ErrInvalidDeviceName) ||
		errors.Is(err, ErrDiscoveryQuery) ||
		errors.Is(err, errUnknownOperation) ||
		errors.Is(err, errInvalidDecision) ||
		errors.Is(err, errAmbiguousTarget) ||
		errors.Is(err, errInvalidRevocationRef) ||
		errors.Is(err, errKeyAwaitingRevocation) ||
		errors.Is(err, errInvalidConsoleGrant) ||
		errors.Is(err, errGuestRequiresKeylessAdd) ||
		relayconfig.IsUsageError(err)
}

func validateSetupRequest(request Request) error {
	if request.Operation != AddProfile && request.Operation != AuthorizeDevice {
		return errUnknownOperation
	}
	if request.Anonymous && (request.AccessKey != "" || request.Operation != AddProfile) {
		return errGuestRequiresKeylessAdd
	}
	if err := request.Installation.ValidateInstallation(request.AccessKey != "", request.Anonymous); err != nil {
		return err
	}
	if request.AccessKey != "" {
		return relayconfig.ValidateRelayURL(request.URL)
	}
	_, err := discoveryBaseURL(request.URL)
	return err
}

func (run *Service) execute(ctx context.Context, request Request, progress func(Progress)) (Result, error) {
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	saved, err := run.dependencies.Store.Load()
	if err != nil {
		return Result{}, err
	}
	plan, err := request.plan(saved)
	if err != nil {
		return Result{}, err
	}
	pending := plan.prior
	if request.Installation.Action == AbandonInstallation {
		local, cancel := context.WithTimeout(ctx, cleanupTimeout)
		defer cancel()
		cleanup := &pairingCleanup{start: request.StartRevocations}
		if saved.revocationStatus(pending.RelayURL) != RevocationClear {
			cleanup.status = RevocationDeferred
		}
		err := run.abandon(local, pending, cleanup)
		return Result{RelayURL: request.URL, Revocations: cleanup.status}, err
	}
	if request.AccessKey != "" {
		return run.install(ctx, plan, run.manualProfile(ctx, saved, request), relayconfig.Config.ReplaceIdentity)
	}
	if request.Anonymous {
		return run.installGuest(ctx, plan)
	}
	if pending != nil {
		if err := request.checkSavedConsole(pending.claimAuthority); err != nil {
			return Result{}, err
		}
		if request.Installation.Action != RestartInstallation {
			return run.resume(ctx, pending, request, progress)
		}
	}
	discovery, err := run.discover(ctx, plan.mount)
	if err != nil {
		return Result{}, err
	}
	if discovery.needsEnrollment(request) || request.Installation.Action == RestartInstallation {
		return run.startEnrollment(ctx, saved, request, plan, discovery, progress)
	}
	return run.install(ctx, plan, discovery.profile(), relayconfig.Config.RefreshMetadata)
}

func (d discovery) profile() relayprofile.Candidate {
	return relayprofile.Candidate{PublicURL: d.RelayURL, Node: d.Node, ConsoleURL: d.ConsoleURL, ManagedTurn: d.ManagedTurn, OfferedFrontend: d.OfferedFrontend}
}

func (run *Service) installGuest(ctx context.Context, plan setupPlan) (Result, error) {
	// Public access can change while the browser is open. Refresh the relay's
	// capabilities without adopting newer local settings as user consent.
	discovery, err := run.discover(ctx, plan.mount)
	if err != nil {
		return Result{}, err
	}
	if discovery.Access != "open" {
		return Result{}, errors.New("relay does not permit guest access")
	}
	return run.install(ctx, plan, discovery.profile(), relayconfig.Config.ReplaceIdentity)
}

// A native owner's address-only setup must not silently become a guest
// installation just because the advertised console was rejected.
func (d discovery) needsEnrollment(request Request) bool {
	switch {
	case request.Operation == AuthorizeDevice, request.TrustedConsoleOrigin != "", d.Access != "open":
		return true
	default:
		return d.Node.Platform == "native" && (d.ConsoleURL != "" || d.consoleErr != nil)
	}
}

func (run *Service) manualProfile(ctx context.Context, saved Snapshot, request Request) relayprofile.Candidate {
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

func (run *Service) startEnrollment(ctx context.Context, saved Snapshot, request Request, plan setupPlan, discovery discovery, progress func(Progress)) (Result, error) {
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
	pending := &browserPairing{
		OperationID: encode(operation), ClaimSecret: encode(secret),
		RelayURL: relaymount.Explicit(discovery.RelayURL), ConsoleURL: discovery.ConsoleURL, RelayConstraint: discovery.relayConstraint,
		RelayRevision: plan.revision, Node: discovery.Node, PublicRelay: discovery.PublicRelay,
		ManagedTurn: discovery.ManagedTurn, OfferedFrontend: discovery.OfferedFrontend,
		GuestAvailable:   discovery.Access == "open" && request.Operation == AddProfile,
		AccountLoginPage: discovery.AccountLoginPage, DeviceName: request.DeviceName,
	}
	// A retry for a retired historical grant must not pick up a fresh
	// installation that happens to accept the same pasted address.
	if request.URL != plan.mount && saved.revocationStatus(request.URL) == RevocationClear {
		pending.InputURL = request.URL
	}

	// Check capacity before asking the user to approve a new destination.
	if _, err := saved.ReplaceIdentity(pending.profile(credential{})); err != nil {
		return Result{}, err
	}
	// Wait outside the store transaction. The revision check below fences a
	// concurrent config edit while the user reviews the destination.
	if err := run.authorizeConsole(ctx, saved, pending, request); err != nil {
		return Result{}, err
	}
	current, err := run.prepareEnrollment(ctx, saved, plan.prior, pending)
	if err != nil {
		return Result{}, err
	}
	if current.relayRevision(pending.RelayURL) != pending.RelayRevision {
		return Result{}, ErrSettingsChanged
	}
	if current.HasPendingInstallation(pending.RelayURL) {
		return Result{}, ErrSetupSuperseded
	}

	// A retired key can occupy the last device slot. Give revocation the
	// browser approval window, without making it a prerequisite for pairing.
	cleanup := run.releaseSlots(ctx, current, request, pending.claimAuthority)
	result, err := run.enroll(ctx, pending, cleanup, progress)
	status, refs := cleanup.finish()
	if errors.Is(err, errGuestSelected) {
		// A restart has already retired the prior claim. Switching to guest
		// keeps the same settings precondition without retiring it again.
		plan.prior = nil
		result, err = run.installGuest(ctx, plan)
		run.dependencies.Log.Info("relay_guest_switch", "operation_id", pending.OperationID,
			"enrollment_id", pending.Enrollment.ID, "settings_changed", errors.Is(err, ErrSettingsChanged), "error", err)
	}
	result.recordCleanup(pending.RelayURL, status, refs)
	return result, err
}

func (run *Service) prepareEnrollment(ctx context.Context, saved Snapshot, prior *installationRecord, pending *browserPairing) (Snapshot, error) {
	if prior == nil && saved.revocationStatus(pending.RelayURL) == RevocationClear {
		return run.dependencies.Store.Load()
	}
	// An import during discovery may have adopted a retired key. Discard
	// obsolete receipts locally even when the import supersedes this pairing.
	return run.dependencies.Store.Update(ctx, func(current *Snapshot) error {
		for _, work := range current.revocationsFor(pending.RelayURL) {
			if work.inUse(*current) {
				delete(current.revocations, work.OperationID)
			}
		}
		if prior == nil {
			return nil
		}
		// Keep the installation until the replacement destination is accepted.
		if current.relayRevision(pending.RelayURL) != pending.RelayRevision {
			return ErrSettingsChanged
		}
		return current.retire(prior)
	})
}
