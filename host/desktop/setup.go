package desktop

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"time"

	"github.com/windshare/windshare/core/networkendpoint"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/relayconfig"
	"github.com/windshare/windshare/engine/relaysetup"
)

type SetupInput struct {
	confirmConsole     relaysetup.ConfirmConsole
	replaceOperationID string
	ReplaceSetupID     string                      `json:"replace_setup_id,omitempty"`
	Anonymous          bool                        `json:"anonymous,omitempty"`
	ID                 string                      `json:"id"`
	RelayURL           string                      `json:"relay_url"`
	FrontURL           string                      `json:"front_url"`
	AccessKey          string                      `json:"access_key,omitempty"`
	RelayOperation     relaysetup.Operation        `json:"relay_operation,omitempty"`
	Preference         *relayconfig.PreferenceEdit `json:"preference,omitempty"`
}

type SetupResult struct {
	receiptID         string
	RevocationPending bool
	IsolatedRecords   int
	FrontendSaved     bool
	RelayURL          string
	RelaySaved        bool
	RelayRemoved      bool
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
	state    setupStepState
	retrying bool
}

type setupStepState interface{ kind() string }
type setupStatus string
type confirmConsoleStep relaysetup.ConsoleConfirmation
type deviceApprovalStep relaysetup.DeviceApproval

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

func (step SetupStep) Approval() *relaysetup.DeviceApproval {
	if approval, ok := step.state.(deviceApprovalStep); ok {
		return (*relaysetup.DeviceApproval)(&approval)
	}
	return nil
}

func (step SetupStep) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Kind     string                          `json:"kind"`
		Prompt   *relaysetup.ConsoleConfirmation `json:"prompt,omitempty"`
		Approval *relaysetup.DeviceApproval      `json:"approval,omitempty"`
		Retrying bool                            `json:"retrying,omitempty"`
	}{step.Kind(), step.Prompt(), step.Approval(), step.retrying})
}

type SetupView struct {
	Step              SetupStep `json:"step,omitzero"`
	guestRequested    bool
	receiptID         string
	State             string                    `json:"state"`
	ID                string                    `json:"id,omitempty"`
	OperationID       string                    `json:"operation_id,omitempty"`
	RelayURL          string                    `json:"relay_url,omitempty"`
	RelayOperation    relaysetup.Operation      `json:"relay_operation,omitempty"`
	FrontendSaved     bool                      `json:"frontend_saved"`
	RelaySaved        bool                      `json:"relay_saved"`
	RelayRemoved      bool                      `json:"relay_removed"`
	IsolatedRecords   int                       `json:"isolated_records,omitempty"`
	RevocationPending bool                      `json:"revocation_pending,omitempty"`
	Recovery          relaysetup.RecoveryAction `json:"recovery,omitempty"`
	Error             *Failure                  `json:"error,omitempty"`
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

// A rendered setup ID authorizes one decision. Only the host may translate it
// into the durable operation ID, which can outlive this desktop session.
func (view SetupView) replacementFor(input SetupInput, operationID string) (string, error) {
	if input.ReplaceSetupID == "" {
		// A different relay is independent. An ordinary key submission must
		// never silently consume a pairing already displayed for this address.
		if view.State == "failed" && view.Recovery == relaysetup.RecoveryContinue &&
			input.AccessKey != "" && input.RelayURL == view.RelayURL && operationID == view.OperationID && input.RelayOperation == view.RelayOperation {
			return "", relaysetup.ErrPendingSetup
		}
		return "", nil
	}
	if view.State != "failed" || (view.Recovery != relaysetup.RecoveryContinue && view.Recovery != relaysetup.RecoveryReplace) {
		return "", relaysetup.ErrSetupSuperseded
	}
	if input.ReplaceSetupID != view.ID || view.receiptID == "" || input.AccessKey == "" ||
		view.OperationID != operationID || input.RelayURL != view.RelayURL || input.RelayOperation != view.RelayOperation ||
		input.FrontURL != "" || input.Anonymous || input.Preference != nil {
		return "", relaysetup.ErrPendingSetup
	}
	return view.receiptID, nil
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
	if a.setup.State == "cancel_failed" || a.setup.Recovery == relaysetup.RecoveryRetryCancel {
		return errors.New("cancel the unfinished relay setup before starting another")
	}
	replacement, err := a.setup.replacementFor(*input, request.OperationID)
	if err != nil {
		return err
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
	// Moving to a different relay releases the form, not this session's
	// responsibility for any unclaimed browser approval it left behind.
	if a.setup.State == "failed" && a.setup.Recovery != relaysetup.RecoveryRevoke {
		if id := a.setup.cleanupID(a.setup.Recovery); id != "" {
			if a.parkedSetups == nil {
				a.parkedSetups = make(map[string]struct{})
			}
			a.parkedSetups[id] = struct{}{}
		}
	}
	a.setup = SetupView{
		ID: input.ID, OperationID: request.OperationID,
		RelayURL: input.RelayURL, RelayOperation: input.RelayOperation,
	}
	a.setupRequests[input.ID] = setupCommand{input: *input, operationID: request.OperationID}
	run := *input
	run.replaceOperationID = replacement
	a.startSetupAttemptLocked(run, stepDiscovering)
	return nil
}

func (input SetupInput) validate() error {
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

func setupRecovery(result SetupResult, err error) relaysetup.RecoveryAction {
	if setupError, ok := errors.AsType[*relaysetup.SetupError](err); ok {
		return setupError.Recovery.Action
	}
	// Only the completed workflow receipt can identify an enrollment to clean up.
	// An input URL alone does not mean this intent acquired that relay's approval.
	if result.RelayURL == "" {
		return relaysetup.RecoveryRestart
	}
	return ""
}

func (a *Application) startSetupAttemptLocked(input SetupInput, step setupStatus) {
	ctx, cancel := context.WithCancel(context.Background())
	a.interruptSetup = cancel
	a.setupStopReason = relaysetup.AbandonPairing
	a.setup.State, a.setup.Step = "running", SetupStep{state: step}
	// A guest retry shares the setup ID but has its own progress.
	a.setupDiagnostics = setupDiagnostics{}
	a.work.Go(func() { a.runSetup(ctx, input) })
}

func (a *Application) clearSetupStepLocked() {
	// Cancellation can clear the prompt before the worker and cleanup finish.
	if kind := a.setup.Step.Kind(); kind != "" {
		a.setupDiagnostics.lastStep = kind
	}
	a.setup.Step = SetupStep{}
}

func (a *Application) reportSetupProgress(progress relaysetup.Progress) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if progress.Stage == "frontend_saved" {
		a.setup.FrontendSaved = true
	}
	if a.setup.State != "running" || a.setup.guestRequested {
		return
	}
	if progress.Stage != "" {
		a.setupDiagnostics.lastProgress = progress.Stage
	}
	switch {
	case progress.Approval != nil:
		// Account lookup may finish while the console is unreachable.
		a.setup.Step.state = deviceApprovalStep(*progress.Approval)
	case progress.Stage == relaysetup.StageInstalling:
		a.setup.Step = SetupStep{state: stepInstalling}
	case progress.PollingChange != "":
		a.setup.Step.retrying = progress.PollingChange == relaysetup.PollRetrying
	case progress.Stage != "frontend_saved":
		return
	}
	a.snapshotLocked()
}

func (a *Application) runSetup(ctx context.Context, input SetupInput) {
	input.confirmConsole = a.requestConsoleConfirmation
	result, err := a.deps.setup(ctx, input, a.reportSetupProgress)
	preferences, preferencesErr := a.deps.load()
	a.mu.Lock()
	guestRequested := a.setup.guestRequested
	a.setup.guestRequested = false
	ownerCommitted := err == nil && result.RelaySaved
	if guestRequested && !ownerCommitted && !a.closing {
		input.Anonymous = true
		input.FrontURL = ""
		a.startSetupAttemptLocked(input, stepGuest)
		a.mu.Unlock()
		return
	}
	if preferencesErr == nil {
		a.preferences = preferences.Preferences(a.deps.defaultFrontend)
	}
	a.setup.FrontendSaved, a.setup.RelaySaved, a.setup.RelayRemoved = a.setup.FrontendSaved || result.FrontendSaved, result.RelaySaved, result.RelayRemoved
	a.setup.RelayURL = result.RelayURL
	a.setup.IsolatedRecords = result.IsolatedRecords
	a.setup.RevocationPending = result.RevocationPending
	a.setup.receiptID = result.receiptID
	recovery := setupRecovery(result, err)
	cleanup := a.setup.cleanupID(recovery)
	delete(a.parkedSetups, cleanup)
	// guestSetup interrupts ctx to switch to anonymous access, not to cancel
	// setup. If owner approval already committed before the interrupt took
	// effect, keep the saved owner credential and finish normally.
	guestSuperseded := guestRequested && ownerCommitted
	// A key switch can still be notifying the old console after the new key
	// is durable. A late cancel must not report that the switch was undone.
	switchCommitted := input.replaceOperationID != "" && result.RelaySaved
	cancelled := (ctx.Err() != nil && !guestSuperseded && !switchCommitted) || a.closing
	a.interruptSetup()
	a.interruptSetup = nil
	a.clearSetupStepLocked()
	if cancelled && !errors.Is(err, relaysetup.ErrRevocationPending) {
		reason := a.setupStopReason
		a.setup.State, a.setup.Recovery = "cancelling", ""
		a.snapshotLocked()
		a.mu.Unlock()
		a.finishSetupStop(cleanup, reason)
		return
	}
	defer a.mu.Unlock()
	if guestSuperseded {
		a.deps.log("host.setup_guest_superseded", map[string]any{
			"setup_id":     a.setup.ID,
			"operation_id": a.setup.OperationID,
			"relay_origin": endpointOrigin(result.RelayURL),
		})
	}
	if err != nil {
		a.setup.State = "failed"
		a.setup.Recovery = recovery
		a.setup.Error = setupFailure(err)
	} else {
		a.setup.State, a.setup.Recovery = "finished", ""
	}
	a.logSetupResult("host.setup_completed")
	if err == nil {
		for _, pending := range a.operations {
			if setupResumesPhase(pending.phase) && result.affectsAdmission(pending.explicitRelays) {
				a.admit(pending)
			}
		}
	}
	a.snapshotLocked()
}

func setupFailure(err error) *Failure {
	if setupErr, ok := errors.AsType[*relaysetup.SetupError](err); ok && setupErr.Recovery.Action == relaysetup.RecoveryReplace {
		return &Failure{Code: "setup_replace", Message: "This relay has an unfinished pairing. Clear the key to resume it, or switch to this key."}
	}
	switch {
	case errors.Is(err, relaysetup.ErrPendingSetup):
		return &Failure{
			Code:    "setup_pending",
			Message: "Finish or cancel the pending pairing first. To resume it, enter only this relay address.",
		}
	case errors.Is(err, relaysetup.ErrSetupSuperseded):
		return failure("setup_superseded", err)
	case errors.Is(err, relaysetup.ErrDamagedSetup):
		return failure("setup_damaged_record", err)
	case errors.Is(err, relaysetup.ErrInvalidDestination):
		return failure("setup_console_origin", err)
	case errors.Is(err, relaysetup.ErrPublicAddress):
		return failure("setup_console_address", err)
	}
	if problem := relaysetup.ConnectionProblemOf(err); problem != "" {
		return failure("setup_"+string(problem), err)
	}
	if errors.Is(err, relaysetup.ErrRevocationPending) {
		return failure("setup_revocation_pending", err)
	}
	return failure("setup_failed", err)
}

const setupCancellationTimeout = 20 * time.Second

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
	if a.setup.State != "running" || a.setup.guestRequested || a.setup.Step.state == stepGuest {
		return nil
	}
	if approval := a.setup.Step.Approval(); approval == nil || !approval.GuestAvailable {
		return errors.New("no guest approval is pending")
	}
	a.setup.guestRequested = true
	a.setup.Step = SetupStep{state: stepGuest}
	a.interruptSetup()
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
	// A terminal setup has already settled; treat late cancellations as idempotent.
	if a.setup.State == "finished" || a.setup.State == "cancelled" {
		return nil
	}
	// Cancelling relay setup aborts only the setup workflow so a blocked share
	// keeps its selection and can retry with another relay or preference.
	// Cancelling the share itself cascades to setup via Application.cancel.
	if a.setup.Recovery == relaysetup.RecoveryRevoke {
		a.startSetupCleanupLocked(relaysetup.AbandonPairing)
	} else {
		a.stopSetupLocked(relaysetup.AbandonPairing)
	}
	return nil
}

func (view SetupView) cleanupID(recovery relaysetup.RecoveryAction) string {
	// A blocked request observes another operation's receipt without owning it.
	if view.RelaySaved || recovery == relaysetup.RecoveryRestart || recovery == relaysetup.RecoveryBlocked || recovery == relaysetup.RecoveryReplace {
		return ""
	}
	return view.receiptID
}

// The application fences admission synchronously, then joins Run before asking
// the setup owner to settle its exact receipt. The first stop intent wins.
func (a *Application) stopSetupLocked(reason relaysetup.StopReason) {
	a.setup.guestRequested = false
	switch a.setup.State {
	case "running":
		a.setupStopReason = reason
		a.setup.State = "cancelling"
		a.clearSetupStepLocked()
		a.interruptSetup()
	case "failed", "cancel_failed":
		// Once local cancellation has settled, neither closing the app nor
		// stopping a share should wait on an unreachable relay a second time.
		if a.setup.Recovery != relaysetup.RecoveryRevoke {
			if a.setup.State == "cancel_failed" {
				reason = relaysetup.AbandonPairing
			}
			a.startSetupCleanupLocked(reason)
		}
	}
}

func (a *Application) startSetupCleanupLocked(reason relaysetup.StopReason) {
	cleanup := a.setup.cleanupID(a.setup.Recovery)
	a.setup.State, a.setup.Recovery, a.setup.Error = "cancelling", "", nil
	a.work.Go(func() { a.finishSetupStop(cleanup, reason) })
}

func (a *Application) finishSetupStop(operationID string, reason relaysetup.StopReason) {
	ctx, cancel := context.WithTimeout(context.Background(), setupCancellationTimeout)
	var err error
	if operationID != "" {
		err = a.deps.stopSetup(ctx, operationID, reason)
	}
	cancel()
	a.mu.Lock()
	defer a.mu.Unlock()
	a.clearSetupStepLocked()
	a.setup.Recovery, a.setup.Error = "", nil
	switch {
	case err == nil && reason == relaysetup.ApplicationShutdown:
		a.deps.log("host.setup_shutdown", map[string]any{"setup_id": a.setup.ID, "operation_id": operationID})
		a.setup = SetupView{State: "idle"}
		a.snapshotLocked()
		return
	case err == nil:
		a.setup.State = "cancelled"
	case errors.Is(err, relaysetup.ErrDamagedSetup):
		// Retrying cleanup cannot restore missing authority. Keep other relays usable.
		a.setup.State = "failed"
		a.setup.Recovery = relaysetup.RecoveryRestart
		a.setup.Error = setupFailure(err)
	case errors.Is(err, relaysetup.ErrRevocationPending):
		a.setup.State = "failed"
		a.setup.Recovery = relaysetup.RecoveryRevoke
		a.setup.Error = setupFailure(err)
	default:
		a.setup.State = "cancel_failed"
		a.setup.Recovery = relaysetup.RecoveryRetryCancel
		a.setup.Error = failure("setup_cancel_failed", err)
	}
	a.logSetupResult("host.setup_cancelled")
	a.snapshotLocked()
}

// Called after joining the active attempt. Recheck only receipts owned by
// this desktop session, never a different client's approvals in the same store.
func (a *Application) releaseParkedSetups() {
	if len(a.parkedSetups) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), setupCancellationTimeout)
	defer cancel()
	for id := range a.parkedSetups {
		if err := a.deps.stopSetup(ctx, id, relaysetup.ApplicationShutdown); err != nil {
			a.deps.log("host.setup_release_failed", map[string]any{"operation_id": id, "error": errorText(err)})
		}
	}
	a.parkedSetups = nil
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
