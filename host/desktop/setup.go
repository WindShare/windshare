package desktop

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"

	"github.com/windshare/windshare/core/networkendpoint"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/relayconfig"
	"github.com/windshare/windshare/engine/relaysetup"
)

type SetupInput struct {
	startRevocations func(relaysetup.RevocationWork)
	confirmConsole   relaysetup.ConfirmConsole
	Anonymous        bool   `json:"anonymous,omitempty"`
	ID               string `json:"id"`
	RelayURL         string `json:"relay_url"`
	FrontURL         string `json:"front_url"`
	relaysetup.InstallationDecision
	AccessKey      string                      `json:"access_key,omitempty"`
	RelayOperation relaysetup.Operation        `json:"relay_operation,omitempty"`
	Preference     *relayconfig.PreferenceEdit `json:"preference,omitempty"`
}

type SetupResult struct {
	uncommittedAttempt string
	Revocations        relaysetup.RevocationStatus
	FrontendSaved      bool
	RelayURL           string
	RelaySaved         bool
	RelayRemoved       bool
}

func (result SetupResult) affectsAdmission(explicitRelays []string) bool {
	// A pinned share uses the shared frontend and credentials for its own routes.
	// Its relay choice is independent of changes to saved defaults.
	if len(explicitRelays) == 0 || result.FrontendSaved {
		return true
	}
	if !result.RelaySaved {
		return false
	}
	saved, err := networkendpoint.NormalizeRelay(result.RelayURL)
	if err != nil {
		return false
	}
	return slices.ContainsFunc(explicitRelays, func(address string) bool {
		current, err := networkendpoint.NormalizeRelay(address)
		return err == nil && current.DialURL == saved.DialURL
	})
}

// Only the wire projection has optional fields. A live decision carries its
// own tag, so polling cannot pair a new step with an old prompt.
type SetupStep struct {
	state             setupStepState
	retrying          bool
	lastApprovalLimit relaysetup.ApprovalLimit
}

type setupStepState interface{ kind() string }
type setupStatus string
type confirmConsoleStep relaysetup.ConsoleConfirmation
type deviceApprovalStep struct {
	VerificationURL string                   `json:"verification_url"`
	UserCode        string                   `json:"user_code"`
	GuestAvailable  bool                     `json:"guest_available"`
	ServiceLogin    *relaysetup.ServiceLogin `json:"service_login,omitempty"`
}

// Keep the live choice out of snapshots. Only the current approval can act
// on it, even if a client replays an earlier snapshot.
func approvalStep(approval relaysetup.DeviceApproval) deviceApprovalStep {
	return deviceApprovalStep{
		VerificationURL: approval.VerificationURL, UserCode: approval.UserCode,
		GuestAvailable: approval.ConnectAsGuest != nil, ServiceLogin: approval.ServiceLogin,
	}
}

const (
	stepDiscovering setupStatus = "discovering"
	stepRequesting  setupStatus = "requesting"
	stepGuest       setupStatus = "guest"
	stepInstalling  setupStatus = relaysetup.StageInstalling
)

func (s setupStatus) kind() string      { return string(s) }
func (confirmConsoleStep) kind() string { return "confirm_console" }
func (deviceApprovalStep) kind() string { return "awaiting_approval" }

func (step SetupStep) Kind() string {
	if step.state == nil {
		return ""
	}
	return step.state.kind()
}

func (step SetupStep) Prompt() *relaysetup.ConsoleConfirmation {
	if prompt, ok := step.state.(confirmConsoleStep); ok {
		return (*relaysetup.ConsoleConfirmation)(&prompt)
	}
	return nil
}

func (step SetupStep) Approval() *deviceApprovalStep {
	if approval, ok := step.state.(deviceApprovalStep); ok {
		return &approval
	}
	return nil
}

func (step SetupStep) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Kind              string                          `json:"kind"`
		Prompt            *relaysetup.ConsoleConfirmation `json:"prompt,omitempty"`
		Approval          *deviceApprovalStep             `json:"approval,omitempty"`
		Retrying          bool                            `json:"retrying,omitempty"`
		LastApprovalLimit relaysetup.ApprovalLimit        `json:"last_approval_limit,omitempty"`
	}{step.Kind(), step.Prompt(), step.Approval(), step.retrying, step.lastApprovalLimit})
}

type SetupView struct {
	Step                    SetupStep                    `json:"step,omitzero"`
	State                   string                       `json:"state"`
	ID                      string                       `json:"id,omitempty"`
	OperationID             string                       `json:"operation_id,omitempty"`
	RelayURL                string                       `json:"relay_url,omitempty"`
	RelayOperation          relaysetup.Operation         `json:"relay_operation,omitempty"`
	FrontendSaved           bool                         `json:"frontend_saved"`
	RelaySaved              bool                         `json:"relay_saved"`
	RelayRemoved            bool                         `json:"relay_removed"`
	InterruptedInstallation relaysetup.InstallationOffer `json:"interrupted_installation,omitzero"`
	RevocationPending       bool                         `json:"revocation_pending,omitempty"`
	SuggestAccessKey        bool                         `json:"suggest_access_key,omitempty"`
	Error                   *Failure                     `json:"error,omitempty"`
}

func (view SetupView) busy() bool { return view.State == "running" || view.State == "cancelling" }

// Snapshot equality includes private fields. Keep per-attempt diagnostics
// outside SetupView so only a visible transition publishes a revision.
type setupDiagnostics struct {
	lastStep     string
	lastProgress string
}

type setupCommand struct {
	input       SetupInput
	operationID string
}

func (a *Application) configure(request Request) error {
	if a.closing {
		return engine.ErrClosed
	}
	input := request.Setup
	if input == nil || !validOperation(input.ID) {
		return errors.New("setup identity is required")
	}
	if previous, ok := a.setupRequests[input.ID]; ok {
		if !reflect.DeepEqual(previous.input, *input) || previous.operationID != request.OperationID {
			return errors.New("setup identity already belongs to another configuration")
		}
		return nil
	}
	if a.setup.busy() {
		return errors.New("relay setup is already running")
	}
	if len(a.setupRequests) >= maximumOperations {
		return errors.New("application setup limit reached")
	}
	if request.OperationID != "" {
		op, ok := a.operations[request.OperationID]
		if !ok {
			return errors.New("creation operation not found")
		}
		if a.reconcileAndProjectLocked(op).State.ended() {
			return errors.New("creation operation has finished")
		}
	}
	if err := input.validate(); err != nil {
		return err
	}
	a.setup = SetupView{
		ID: input.ID, OperationID: request.OperationID,
		RelayURL: input.RelayURL, RelayOperation: input.RelayOperation,
	}
	a.setupRequests[input.ID] = setupCommand{input: *input, operationID: request.OperationID}
	a.startSetupLocked(*input)
	return nil
}

func (input SetupInput) validate() error {
	if err := input.ValidateInstallation(input.AccessKey != "", input.Anonymous); err != nil {
		return err
	}
	if input.Action != "" && (input.RelayURL == "" || input.FrontURL != "") {
		return errors.New("installation decision requires a relay only")
	}
	if input.Preference != nil && (input.RelayURL != "" || input.FrontURL != "" || input.Anonymous) {
		return errors.New("invalid sharing settings request")
	}
	if input.RelayURL == "" {
		if input.RelayOperation != "" || input.AccessKey != "" {
			return errors.New("relay operation and access key require a relay URL")
		}
	} else if input.RelayOperation != relaysetup.AddProfile && input.RelayOperation != relaysetup.AuthorizeDevice {
		return errors.New("invalid relay setup operation")
	}
	if input.Anonymous && (input.RelayURL == "" || input.AccessKey != "" || input.RelayOperation != relaysetup.AddProfile) {
		return errors.New("guest access requires adding a relay without a key")
	}
	if input.Preference == nil && input.RelayURL == "" && input.FrontURL == "" {
		return errors.New("enter a relay or frontend URL")
	}
	if input.FrontURL != "" {
		return relayconfig.ValidateFrontURL(input.FrontURL)
	}
	return nil
}

func (a *Application) startSetupLocked(input SetupInput) {
	ctx, cancel := context.WithCancelCause(context.Background())
	a.interruptSetup = cancel
	switch input.Action {
	case relaysetup.AbandonInstallation:
		// A second Cancel must not interrupt the local retirement.
		a.setup.State, a.setup.Step = "cancelling", SetupStep{}
	case relaysetup.ResumeInstallation:
		a.setup.State, a.setup.Step = "running", SetupStep{state: stepInstalling}
	default:
		a.setup.State, a.setup.Step = "running", SetupStep{state: stepDiscovering}
	}
	a.setupDiagnostics = setupDiagnostics{}
	a.work.Go(func() { a.runSetup(ctx, input) })
}

func (a *Application) clearSetupStepLocked() {
	// Cancellation can clear the prompt before the worker and cleanup finish.
	if kind := a.setup.Step.Kind(); kind != "" {
		a.setupDiagnostics.lastStep = kind
	}
	a.connectAsGuest = nil
	a.setup.Step = SetupStep{}
}

func (a *Application) reportSetupProgress(progress relaysetup.Progress) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if progress.Stage == "frontend_saved" {
		a.setup.FrontendSaved = true
	}
	if a.setup.State != "running" || (a.setup.Step.state == stepGuest && progress.Stage != relaysetup.StageInstalling) {
		return
	}
	if progress.Stage != "" {
		a.setupDiagnostics.lastProgress = progress.Stage
	}
	switch {
	case progress.Approval != nil:
		// Account lookup may finish while the console is unreachable.
		a.connectAsGuest = progress.Approval.ConnectAsGuest
		a.setup.Step.state = approvalStep(*progress.Approval)
	case progress.Stage == relaysetup.StageInstalling:
		a.connectAsGuest = nil
		a.setup.Step = SetupStep{state: stepInstalling}
	case progress.PollingChange != "" || progress.ApprovalLimitNotice != "":
		if progress.PollingChange != "" {
			a.setup.Step.retrying = progress.PollingChange == relaysetup.PollRetrying
		}
		if progress.ApprovalLimitNotice != "" && a.setup.Step.Approval() != nil {
			a.setup.Step.lastApprovalLimit = progress.ApprovalLimitNotice
		}
	case progress.Stage != "frontend_saved":
		return
	}
	a.snapshotLocked()
}

func (a *Application) runSetup(ctx context.Context, input SetupInput) {
	input.confirmConsole = a.requestConsoleConfirmation
	var revocations <-chan relaysetup.RevocationStatus
	input.startRevocations = func(work relaysetup.RevocationWork) {
		// A replacement may itself be abandoned while the old credential
		// is still being revoked. Run both immediately and join their results.
		previous := revocations
		done := make(chan relaysetup.RevocationStatus, 1)
		revocations = done
		a.work.Go(func() {
			status := work(a.lifetime)
			if previous != nil && <-previous != relaysetup.RevocationClear {
				status = relaysetup.RevocationDeferred
			}
			done <- status
		})
	}
	result, err := a.deps.setup(ctx, input, a.reportSetupProgress)
	preferences, preferencesErr := a.deps.load()
	a.mu.Lock()
	// Serialize the final intent check with cancelSetupRequest. The engine
	// may have returned before Cancel arrived, even during the load above.
	cause := context.Cause(ctx)
	if errors.Is(cause, engine.ErrUserCancelled) && result.uncommittedAttempt != "" {
		// Cancelling holds the setup slot until publication. Keep storage
		// and network I/O outside mu and never replay a frontend or key edit.
		a.mu.Unlock()
		a.deps.log("host.setup_abandon_interrupted", map[string]any{"setup_id": input.ID, "relay_origin": endpointOrigin(input.RelayURL)})
		input = SetupInput{
			ID: input.ID, RelayURL: input.RelayURL, RelayOperation: input.RelayOperation,
			InstallationDecision: relaysetup.InstallationDecision{Action: relaysetup.AbandonInstallation, Attempt: result.uncommittedAttempt},
			startRevocations:     input.startRevocations,
		}
		result, err = a.deps.setup(context.WithoutCancel(ctx), input, nil)
		a.mu.Lock()
	}
	if preferencesErr == nil {
		a.preferences = preferences.Preferences(a.deps.defaultFrontend)
	}
	// Fast responses can already be reflected in the first settled snapshot.
	select {
	case result.Revocations = <-revocations:
		revocations = nil
	default:
	}
	a.publishSetupResultLocked(input, result, err, cause)
	a.mu.Unlock()
	if revocations != nil {
		a.settleRelayRevocations(input.ID, <-revocations == relaysetup.RevocationClear)
	}
}

func (a *Application) publishSetupResultLocked(input SetupInput, result SetupResult, err, cause error) {
	discard := input.Action == relaysetup.AbandonInstallation
	a.setup.FrontendSaved, a.setup.RelaySaved, a.setup.RelayRemoved = a.setup.FrontendSaved || result.FrontendSaved, result.RelaySaved, result.RelayRemoved
	a.setup.RelayURL = result.RelayURL
	a.setup.RevocationPending = result.Revocations != relaysetup.RevocationClear
	// A late cancellation cannot roll back a committed local change.
	committed := err == nil && result.RelaySaved
	cancelRequested := cause != nil || discard || a.closing
	a.interruptSetup(nil)
	a.interruptSetup = nil
	a.clearSetupStepLocked()
	if cancelRequested && !committed && cancellationConfirmed(discard, err) {
		a.setup.State = "cancelled"
		a.logSetupResult("host.setup_cancelled")
		a.snapshotLocked()
		return
	}
	if err != nil {
		a.setup.State = "failed"
		if interrupted, ok := errors.AsType[*relaysetup.InterruptedInstallation](err); ok {
			a.setup.InterruptedInstallation = interrupted.InstallationOffer
		}
		a.setup.SuggestAccessKey = relaysetup.SuggestAccessKey(err)
		a.setup.Error = setupFailure(err)
	} else {
		a.setup.State = "finished"
	}
	a.logSetupResult("host.setup_completed")
	if committed && result.Revocations == relaysetup.RevocationDue && !a.closing {
		// The local profile is usable now. A one-shot retry belongs to the
		// application lifetime and must never occupy the next setup slot.
		a.work.Go(func() { a.finishRelayRevocations(input.ID, result.RelayURL) })
	}
	// Once setup succeeds, each share's current phase determines whether it
	// still needs the settings. A late cancellation may concern only one share.
	if err == nil && !a.closing {
		for _, pending := range a.operations {
			if setupResumesPhase(pending.phase) && result.affectsAdmission(pending.explicitRelays) {
				a.admit(pending)
			}
		}
	}
	a.snapshotLocked()
}

func cancellationConfirmed(discard bool, err error) bool {
	if discard {
		return err == nil
	}
	return !errors.Is(err, relayconfig.ErrCommitUnknown) &&
		!errors.Is(err, relaysetup.ErrSetupSuperseded) &&
		!errors.Is(err, relaysetup.ErrRevocationPending) &&
		!errors.Is(err, relaysetup.ErrCancellationUnconfirmed)
}

func (a *Application) finishRelayRevocations(id, address string) {
	err := a.deps.retryRelayRevocations(a.lifetime, address)
	a.settleRelayRevocations(id, err == nil)
}

func (a *Application) settleRelayRevocations(id string, cleared bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.deps.log("host.relay_revocations_settled", map[string]any{"setup_id": id, "pending": !cleared, "current": a.setup.ID == id})
	if a.closing {
		return
	}
	if a.setup.ID == id {
		a.setup.RevocationPending = !cleared
	}
	// The settings page may still show this relay after another setup took
	// over. Invalidate its on-demand recovery view without replacing that setup.
	a.relayRecoveryRevision++
	a.snapshotLocked()
}

func setupFailure(err error) *Failure {
	if errors.Is(err, relaysetup.ErrRevocationPending) {
		// Keep pending revocation as the primary error code so every consumer sees
		// that local pairing is gone while preserving any network/proxy cause separately.
		result := failure("setup_revocation_pending", err)
		if problem := relaysetup.ConnectionProblemOf(err); problem != "" {
			result.ConnectionProblem = string(problem)
		}
		return result
	}
	switch {
	case errors.Is(err, relaysetup.ErrCancellationUnconfirmed):
		return failure("setup_cancellation_unconfirmed", relaysetup.ErrCancellationUnconfirmed)
	case errors.Is(err, relaysetup.ErrInstallationPending):
		return failure("setup_installation_pending", err)
	case errors.Is(err, relaysetup.ErrSettingsChanged):
		return failure("setup_settings_changed", err)
	case errors.Is(err, relaysetup.ErrSetupSuperseded):
		return failure("setup_superseded", err)
	case errors.Is(err, relaysetup.ErrInvalidDestination):
		return failure("setup_console_origin", err)
	case errors.Is(err, relaysetup.ErrPublicAddress):
		return failure("setup_console_address", err)
	case errors.Is(err, relaysetup.ErrCredentialCapacity):
		return failure("setup_credential_capacity", err)
	case errors.Is(err, relaysetup.ErrAccountCredentialCapacity):
		return failure("setup_account_credential_capacity", err)
	case errors.Is(err, relaysetup.ErrDenied):
		return failure("setup_access_denied", err)
	case errors.Is(err, relaysetup.ErrInvalidProxySource):
		return failure("setup_proxy_source", err)
	}
	if problem := relaysetup.ConnectionProblemOf(err); problem != "" {
		result := failure("setup_"+string(problem), err)
		result.ConnectionProblem = string(problem)
		return result
	}
	return failure("setup_failed", err)
}

func (a *Application) guestSetup(id string) error {
	if id == "" {
		return errors.New("no guest approval is pending")
	}
	if a.setup.ID != id {
		if _, known := a.setupRequests[id]; known {
			return nil
		}
		return errors.New("no guest approval is pending")
	}
	// Late, duplicate, or replayed guest opt-ins for a setup that already switched
	// to guest access or left the running approval phase are idempotent no-ops.
	if a.setup.State != "running" || a.setup.Step.state == stepGuest {
		return nil
	}
	if a.setup.Step.Approval() == nil || a.connectAsGuest == nil {
		return errors.New("no guest approval is pending")
	}
	if !a.connectAsGuest() {
		a.deps.log("host.setup_guest_superseded", map[string]any{"setup_id": id, "operation_id": a.setup.OperationID, "relay_origin": endpointOrigin(a.setup.RelayURL)})
		return nil
	}
	a.connectAsGuest = nil
	a.setup.Step = SetupStep{state: stepGuest}
	a.setupDiagnostics = setupDiagnostics{}
	return nil
}

func (a *Application) cancelSetupRequest(id string) error {
	if id == "" {
		return errors.New("setup_id is required")
	}
	if a.setup.ID != id {
		if _, known := a.setupRequests[id]; known {
			return nil
		}
		return errors.New("relay setup not found")
	}
	a.stopSetupLocked(engine.ErrUserCancelled)
	return nil
}

func (a *Application) stopSetupLocked(cause error) {
	if a.setup.State != "running" {
		return
	}
	a.setup.State = "cancelling"
	a.clearSetupStepLocked()
	a.interruptSetup(cause)
}

// A setup owns at most one console decision. Keep the waiter out of snapshots:
// reconnects can render the same question, but never answer it.
func (a *Application) requestConsoleConfirmation(ctx context.Context, prompt relaysetup.ConsoleConfirmation) error {
	a.mu.Lock()
	if a.closing || a.setup.State != "running" || ctx.Err() != nil {
		a.mu.Unlock()
		return context.Canceled
	}
	approved := make(chan struct{})
	a.consoleApproval = approved
	a.setup.Step = SetupStep{state: confirmConsoleStep(prompt)}
	a.snapshotLocked()
	a.mu.Unlock()

	select {
	case <-ctx.Done():
		a.mu.Lock()
		if a.consoleApproval == approved {
			a.consoleApproval = nil
			a.clearSetupStepLocked()
		}
		a.mu.Unlock()
		return ctx.Err()
	case <-approved:
		return ctx.Err()
	}
}

// The command may be replayed across a control connection loss. An old
// setup ID must never authorize the currently displayed destination.
func (a *Application) confirmConsole(id string) error {
	if id == "" {
		return errors.New("setup_id is required")
	}
	if a.setup.ID != id || a.setup.State != "running" || a.setup.Step.Prompt() == nil || a.consoleApproval == nil {
		if _, known := a.setupRequests[id]; known {
			return nil
		}
		return errors.New("no console confirmation is pending")
	}
	a.setup.Step = SetupStep{state: stepRequesting}
	close(a.consoleApproval)
	a.consoleApproval = nil
	return nil
}
