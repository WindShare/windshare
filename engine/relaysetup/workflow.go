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

func (run *workflow) emit(progress func(Progress), event Progress) {
	run.dependencies.Log.Info("relay_setup", "stage", event.Stage, "operation_id", event.OperationID,
		"enrollment_id", event.EnrollmentID, "service_login", event.ServiceLogin != nil, "retry_after", event.RetryAfter)
	if progress != nil {
		progress(event)
	}
}

var (
	errUnknownOperation        = errors.New("unknown relay setup operation")
	errGuestRequiresKeylessAdd = errors.New("guest access requires adding a relay without a key")
)

// IsUsageError reports whether err is a caller input or configuration usage
// failure that cannot succeed by retrying the unchanged setup request.
func IsUsageError(err error) bool {
	return errors.Is(err, ErrInvalidDeviceName) ||
		errors.Is(err, ErrDiscoveryQuery) ||
		errors.Is(err, errUnknownOperation) ||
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
	if pending := saved.Pending; pending != nil {
		if !request.Anonymous && pending.matches(request) {
			return run.enroll(ctx, saved, progress)
		}
		saved, err = run.releaseForReplacement(ctx, pending, request)
		if err != nil {
			return Result{}, err
		}
	}
	if request.AccessKey != "" {
		return run.installManualKey(ctx, saved, request)
	}
	if work, ok := saved.revocationFor(request.URL); ok {
		if err := run.revoke(ctx, work); err != nil {
			return Result{}, err
		}
		// A replay after cancellation must never launch a replacement approval.
		return Result{}, ErrSetupSuperseded
	}
	discovery, err := run.discover(ctx, request.URL)
	if err != nil {
		return Result{}, err
	}
	candidate := relayprofile.Candidate{PublicURL: discovery.RelayURL, Node: discovery.Node, ConsoleURL: discovery.ConsoleURL, ManagedTurn: discovery.ManagedTurn, OfferedFrontend: discovery.OfferedFrontend}
	guest := discovery.Access == "open"
	if request.Anonymous && !guest {
		return Result{}, errors.New("relay does not permit guest access")
	}
	if guest && request.Operation == AddProfile && (request.Anonymous || discovery.Node.Platform != "native" || discovery.ConsoleURL == "") {
		update := relayconfig.Config.RefreshMetadata
		if request.Anonymous {
			update = relayconfig.Config.ReplaceIdentity
		}
		return run.install(ctx, saved.SettingsRevision(), candidate, update)
	}
	return run.startEnrollment(ctx, saved, request, discovery, progress)
}

func (run *workflow) releaseForReplacement(ctx context.Context, pending *PendingSetup, request Request) (Snapshot, error) {
	// Interrupted approvals can expire with no client running. Reap them
	// before rejecting an unrelated setup, including an offline key import.
	if approval, ok := pending.phase.(awaiting); ok && run.dependencies.Now().UnixMilli() >= approval.Enrollment.ExpiresAt {
		saved, err := run.clearPending(ctx, pending)
		if err == nil {
			run.emit(nil, Progress{Stage: "expired", OperationID: pending.OperationID, EnrollmentID: approval.Enrollment.ID})
		}
		return saved, err
	}
	if !request.Anonymous || !pending.matches(request) || !pending.GuestAvailable {
		return Snapshot{}, ErrPendingSetup
	}
	if err := run.cancelPending(ctx, pending); err != nil {
		return Snapshot{}, err
	}
	return run.dependencies.Store.Load()
}

func (run *workflow) installManualKey(ctx context.Context, saved Snapshot, request Request) (Result, error) {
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
	return run.install(ctx, saved.SettingsRevision(), profile, relayconfig.Config.ReplaceIdentity)
}

func (run *workflow) startEnrollment(ctx context.Context, saved Snapshot, request Request, discovery discovery, progress func(Progress)) (Result, error) {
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
	saved.Pending = &PendingSetup{
		SettingsRevision: saved.SettingsRevision(), OperationID: encode(operation), Node: discovery.Node, GuestAvailable: discovery.Access == "open" && request.Operation == AddProfile, PublicRelay: discovery.PublicRelay,
		RelayURL: discovery.RelayURL, ConsoleURL: discovery.ConsoleURL, ManagedTurn: discovery.ManagedTurn, OfferedFrontend: discovery.OfferedFrontend,
		AccountLoginPage: discovery.AccountLoginPage, DeviceName: request.DeviceName, ClaimSecret: encode(secret), Operation: request.Operation, phase: requesting{}}

	// Persist the claimant before the first request; a lost response can recover by digest.
	pending := saved.Pending
	saved, err := run.dependencies.Store.Update(ctx, func(current *Snapshot) error {
		if current.Pending != nil {
			return ErrPendingSetup
		}
		if work, exists := current.revocationFor(pending.RelayURL); exists {
			return work.failure(ErrSetupSuperseded)
		}
		if _, exists := current.revocations[pending.OperationID]; exists {
			return ErrSetupSuperseded
		}
		if current.SettingsRevision() != pending.SettingsRevision {
			return errSettingsChangedBeforePending
		}
		// Detect capacity and selection failures before asking anyone to approve.
		if _, err := current.ReplaceIdentity(pending.profile("")); err != nil {
			return err
		}
		current.Pending = pending
		return nil
	})
	if err != nil {
		return Result{}, err
	}
	return run.enroll(ctx, saved, progress)
}
