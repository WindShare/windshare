package desktop

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"sync"
	"time"

	"github.com/windshare/windshare/core/networkendpoint"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/relayconfig"
	"github.com/windshare/windshare/engine/relaysetup"
)

type SetupInput struct {
	confirmConsole relaysetup.ConfirmConsole
	replacement    relaysetup.KeyReplacement
	// Guest retry retires the interrupted pairing via anonymous setup rather
	// than KeyReplacement; keep its ID until the anonymous save commits.
	guestReplacedID string
	ReplaceSetupID  string                      `json:"replace_setup_id,omitempty"`
	Anonymous       bool                        `json:"anonymous,omitempty"`
	ID              string                      `json:"id"`
	RelayURL        string                      `json:"relay_url"`
	FrontURL        string                      `json:"front_url"`
	AccessKey       string                      `json:"access_key,omitempty"`
	RelayOperation  relaysetup.Operation        `json:"relay_operation,omitempty"`
	Preference      *relayconfig.PreferenceEdit `json:"preference,omitempty"`
}

func (input SetupInput) replacedPairingID() string {
	if id := input.replacement.Target().OperationID; id != "" {
		return id
	}
	return input.guestReplacedID
}

type SetupResult struct {
	receipt           relaysetup.PairingReceipt
	replacement       relaysetup.KeyReplacement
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
	state             setupStepState
	retrying          bool
	lastApprovalLimit relaysetup.ApprovalLimit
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
		Kind              string                          `json:"kind"`
		Prompt            *relaysetup.ConsoleConfirmation `json:"prompt,omitempty"`
		Approval          *relaysetup.DeviceApproval      `json:"approval,omitempty"`
		Retrying          bool                            `json:"retrying,omitempty"`
		LastApprovalLimit relaysetup.ApprovalLimit        `json:"last_approval_limit,omitempty"`
	}{step.Kind(), step.Prompt(), step.Approval(), step.retrying, step.lastApprovalLimit})
}

type SetupView struct {
	Step              SetupStep `json:"step,omitzero"`
	guestRequested    bool
	receipt           relaysetup.PairingReceipt
	replacement       relaysetup.KeyReplacement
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
	SuggestAccessKey  bool                      `json:"suggest_access_key,omitempty"`
	Error             *Failure                  `json:"error,omitempty"`
}

func (view SetupView) busy() bool { return view.State == "running" || view.State == "cancelling" }

func (view SetupView) pausedPairing() bool {
	return view.State == "failed" &&
		(view.Recovery == relaysetup.RecoveryContinue || view.Recovery == relaysetup.RecoveryCancel)
}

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

// A rendered setup ID authorizes one decision. Only the host can resolve it
// to the exact pairing acquisition offered by the engine.
func (view SetupView) replacementFor(input SetupInput, operationID string) (relaysetup.KeyReplacement, error) {
	var none relaysetup.KeyReplacement
	if input.ReplaceSetupID == "" {
		// A different relay is independent. An ordinary key submission must
		// never silently consume a pairing already displayed for this address.
		if view.State == "failed" && view.Recovery == relaysetup.RecoveryContinue &&
			input.AccessKey != "" && input.RelayURL == view.RelayURL && operationID == view.OperationID && input.RelayOperation == view.RelayOperation {
			return none, relaysetup.ErrPendingSetup
		}
		return none, nil
	}
	if view.State != "failed" || view.replacement == none {
		return none, relaysetup.ErrSetupSuperseded
	}
	if input.ReplaceSetupID != view.ID || input.AccessKey == "" ||
		view.OperationID != operationID || input.RelayURL != view.RelayURL || input.RelayOperation != view.RelayOperation ||
		input.FrontURL != "" || input.Anonymous || input.Preference != nil {
		return none, relaysetup.ErrPendingSetup
	}
	return view.replacement, nil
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
	a.setup = SetupView{
		ID: input.ID, OperationID: request.OperationID,
		RelayURL: input.RelayURL, RelayOperation: input.RelayOperation,
	}
	a.setupRequests[input.ID] = setupCommand{input: *input, operationID: request.OperationID}
	run := *input
	run.replacement = replacement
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

func setupRecovery(result SetupResult, err error) (action relaysetup.RecoveryAction, suggestAccessKey bool) {
	if setupError, ok := errors.AsType[*relaysetup.SetupError](err); ok {
		return setupError.Recovery.Action, setupError.SuggestAccessKey()
	}
	// Only the completed workflow receipt can identify an enrollment to clean up.
	// An input URL alone does not mean this intent acquired that relay's approval.
	if result.RelayURL == "" {
		return relaysetup.RecoveryRestart, false
	}
	return "", false
}

func (a *Application) startSetupAttemptLocked(input SetupInput, step setupStatus) {
	ctx, cancel := context.WithCancel(context.Background())
	a.interruptSetup = cancel
	a.setupStopSource = stopPairing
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
	result, err := a.deps.setup(ctx, input, a.reportSetupProgress)
	preferences, preferencesErr := a.deps.load()
	a.mu.Lock()
	guestRequested := a.setup.guestRequested
	a.setup.guestRequested = false
	ownerCommitted := err == nil && result.RelaySaved
	recovery, suggestAccessKey := setupRecovery(result, err)
	a.recordPairingLocked(result, recovery, input.replacedPairingID())
	if guestRequested && !ownerCommitted && !a.closing {
		input.Anonymous = true
		input.FrontURL = ""
		input.guestReplacedID = result.receipt.OperationID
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
	a.setup.receipt, a.setup.replacement = result.receipt, result.replacement
	// guestSetup interrupts ctx to switch to anonymous access, not to cancel
	// setup. If owner approval already committed before the interrupt took
	// effect, keep the saved owner credential and finish normally.
	guestSuperseded := guestRequested && ownerCommitted
	// A key switch can still be notifying the old console after the new key
	// is durable. A late cancel must not report that the switch was undone.
	switchCommitted := input.replacement.Target().OperationID != "" && result.RelaySaved
	cancelled := (ctx.Err() != nil && !guestSuperseded && !switchCommitted) || a.closing
	a.interruptSetup()
	a.interruptSetup = nil
	a.clearSetupStepLocked()
	if a.setupStopSource == stopWithShare {
		a.abandonParkedLocked(a.setup.OperationID, result.receipt.OperationID)
	}
	if cancelled && !errors.Is(err, relaysetup.ErrRevocationPending) {
		cleanup, reason := a.takeSetupCleanupLocked(recovery, a.setupStopSource)
		a.setup.State = "cancelling"
		a.setup.clearFailure()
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
		a.setup.Recovery, a.setup.SuggestAccessKey = recovery, suggestAccessKey
		a.setup.Error = setupFailure(err)
	} else {
		a.setup.State = "finished"
		a.setup.clearFailure()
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
	if errors.Is(err, relaysetup.ErrRevocationPending) {
		// Keep pending revocation as the primary error code so every consumer sees
		// that local pairing is gone while preserving any network/proxy cause separately.
		result := failure("setup_revocation_pending", err)
		if problem := relaysetup.ConnectionProblemOf(err); problem != "" {
			result.ConnectionProblem = string(problem)
		}
		return result
	}
	if setupErr, ok := errors.AsType[*relaysetup.SetupError](err); ok && setupErr.Recovery.Action == relaysetup.RecoveryReplace && errors.Is(err, relaysetup.ErrPendingSetup) {
		if setupErr.Recovery.SettingsChanged {
			return &Failure{
				Code:    "setup_replace_conflict",
				Message: "This relay has an outdated pairing after settings changed. Switch to this key, or clear the key and submit again to cancel the old pairing.",
			}
		}
		return &Failure{Code: "setup_replace", Message: "This relay has an unfinished pairing. Clear the key to resume it, or switch to this key."}
	}
	switch {
	case errors.Is(err, relaysetup.ErrPendingSetup):
		return &Failure{
			Code:    "setup_pending",
			Message: "This relay has an unfinished pairing. Finish or cancel it first.",
		}
	case errors.Is(err, relaysetup.ErrSettingsChanged):
		// Only RecoveryCancel presents a Cancel setup action; other recoveries allow retrying directly.
		if setupErr, ok := errors.AsType[*relaysetup.SetupError](err); ok && setupErr.Recovery.Action == relaysetup.RecoveryCancel {
			return failure("setup_settings_changed_pending", err)
		}
		return failure("setup_settings_changed", err)
	case errors.Is(err, relaysetup.ErrSetupSuperseded):
		return failure("setup_superseded", err)
	case errors.Is(err, relaysetup.ErrDamagedSetup):
		return failure("setup_damaged_record", err)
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

const (
	setupCancellationTimeout = 20 * time.Second
	// Keep shutdown fallback bounded like relaysetup's approval dismissal so an
	// unreachable console cannot stall application exit for the full cancel budget.
	shutdownReleaseTimeout = 3 * time.Second
)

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
		a.startSetupCleanupLocked(stopPairing)
	} else {
		a.stopSetupLocked(stopPairing)
	}
	return nil
}

func (view SetupView) cleanupReceipt(recovery relaysetup.RecoveryAction) relaysetup.PairingReceipt {
	// A blocked request observes another operation's receipt without owning it.
	if view.RelaySaved || !recovery.AllowsCleanup() {
		return relaysetup.PairingReceipt{}
	}
	return view.receipt
}

// The application fences admission synchronously, then joins Run before asking
// the setup owner to settle its exact receipt. The first stop intent wins.
func (a *Application) stopSetupLocked(source setupStopSource) {
	a.setup.guestRequested = false
	switch a.setup.State {
	case "running":
		a.setupStopSource = source
		a.setup.State = "cancelling"
		a.clearSetupStepLocked()
		a.interruptSetup()
	case "failed", "cancel_failed":
		// Once local cancellation has settled, neither closing the app nor
		// stopping a share should wait on an unreachable relay a second time.
		if a.setup.Recovery != relaysetup.RecoveryRevoke {
			if a.setup.State == "cancel_failed" {
				source = stopPairing
			}
			a.startSetupCleanupLocked(source)
		}
	}
}

func (view *SetupView) clearFailure() {
	view.Recovery, view.SuggestAccessKey, view.Error = "", false, nil
	view.replacement = relaysetup.KeyReplacement{}
}

func (a *Application) startSetupCleanupLocked(source setupStopSource) {
	cleanup, reason := a.takeSetupCleanupLocked(a.setup.Recovery, source)
	a.setup.State = "cancelling"
	a.setup.clearFailure()
	a.work.Go(func() { a.finishSetupStop(cleanup, reason) })
}

func (a *Application) finishSetupStop(receipt relaysetup.PairingReceipt, reason relaysetup.StopReason) {
	ctx, cancel := context.WithTimeout(context.Background(), setupCancellationTimeout)
	var err error
	if receipt.OperationID != "" {
		err = a.deps.stopSetup(ctx, receipt, reason)
	}
	cancel()
	a.mu.Lock()
	defer a.mu.Unlock()
	a.clearSetupStepLocked()
	a.setup.clearFailure()
	switch {
	case err == nil && reason == relaysetup.ApplicationShutdown:
		a.deps.log("host.setup_shutdown", map[string]any{"setup_id": a.setup.ID, "operation_id": receipt.OperationID})
		a.setup = SetupView{State: "idle"}
		a.snapshotLocked()
		return
	case err == nil:
		a.setup.State = "cancelled"
	case errors.Is(err, relaysetup.ErrRevocationPending):
		a.setup.State = "failed"
		a.setup.Recovery = relaysetup.RecoveryRevoke
		a.setup.Error = setupFailure(err)
	case errors.Is(err, relaysetup.ErrSetupSuperseded):
		a.setup.State = "failed"
		a.setup.Recovery = relaysetup.RecoveryBlocked
		a.setup.Error = setupFailure(err)
	case errors.Is(err, relaysetup.ErrDamagedSetup):
		// Retrying cleanup cannot restore missing authority. Keep other relays usable.
		a.setup.State = "failed"
		a.setup.Recovery = relaysetup.RecoveryRestart
		a.setup.Error = setupFailure(err)
	default:
		a.setup.State = "cancel_failed"
		a.setup.Recovery = relaysetup.RecoveryRetryCancel
		a.setup.Error = failure("setup_cancel_failed", err)
	}
	a.logSetupResult("host.setup_cancelled")
	a.snapshotLocked()
}

type setupStopSource uint8

const (
	stopPairing setupStopSource = iota
	stopWithShare
	stopOnExit
)

// The form controls a single attempt. A share can own several unfinished
// pairings, and a retry can use an enrollment that the share never created.
type sessionPairing struct {
	receipt relaysetup.PairingReceipt
	shareID string
	onExit  relaysetup.StopReason
}

func (a *Application) recordPairingLocked(result SetupResult, recovery relaysetup.RecoveryAction, replacedPairingID string) {
	if result.RelaySaved {
		delete(a.pairings, replacedPairingID)
	}
	receipt := result.receipt
	id := receipt.OperationID
	if id == "" {
		return
	}
	if result.RelaySaved || !recovery.AllowsCleanup() || recovery == relaysetup.RecoveryRevoke {
		delete(a.pairings, id)
		return
	}
	// Only the creating share can retain cascade rights through uninterrupted
	// retries. A gap means a different client resumed the enrollment in between.
	previous := a.pairings[id]
	if previous.receipt == receipt {
		// Retaining a receipt after a rejected key switch is not a new resume.
		return
	}
	shareID := a.setup.OperationID
	if receipt.ResumeCount != 0 && (previous.shareID != shareID || previous.receipt.ResumeCount+1 != receipt.ResumeCount) {
		shareID = ""
	}
	a.pairings[id] = sessionPairing{receipt: receipt, shareID: shareID, onExit: relaysetup.ApplicationShutdown}
	a.deps.log("host.pairing_acquired", map[string]any{
		"setup_id": a.setup.ID, "operation_id": a.setup.OperationID, "pairing_id": id,
		"resume_count": receipt.ResumeCount, "owner_share_id": shareID,
	})
}

func (a *Application) takeSetupCleanupLocked(recovery relaysetup.RecoveryAction, source setupStopSource) (relaysetup.PairingReceipt, relaysetup.StopReason) {
	receipt := a.setup.cleanupReceipt(recovery)
	reason := relaysetup.AbandonPairing
	switch source {
	case stopWithShare:
		if owner := a.pairings[receipt.OperationID]; owner.shareID != a.setup.OperationID || owner.receipt != receipt {
			// Interrupt this form, but leave a borrowed pairing available on disk.
			return relaysetup.PairingReceipt{}, reason
		}
	case stopOnExit:
		reason = relaysetup.ApplicationShutdown
	}
	delete(a.pairings, receipt.OperationID)
	return receipt, reason
}

func (a *Application) cancelShareSetupsLocked(shareID string) {
	if a.closing {
		return
	}
	if a.setup.OperationID == shareID {
		a.stopSetupLocked(stopWithShare)
		if a.interruptSetup != nil && a.setupStopSource == stopWithShare {
			// The worker may be refreshing one of our own receipts. Join it
			// before selecting the remaining pairings, even on command replay.
			return
		}
	}
	a.abandonParkedLocked(shareID, "")
}

func (a *Application) abandonParkedLocked(shareID, activeID string) {
	for id, pairing := range a.pairings {
		if id == activeID || pairing.shareID != shareID {
			continue
		}
		if a.closing {
			// Shutdown is already underway; defer to releaseParkedSetups with a
			// fresh short context instead of spawning a worker on a canceled lifetime.
			pairing.onExit = relaysetup.AbandonPairing
			a.pairings[id] = pairing
			continue
		}
		delete(a.pairings, id)
		// An unreachable console must not consume another pairing's chance to
		// settle locally. Bind to lifetime so shutdown aborts remote revocation
		// once the local receipt is durable, falling back to releaseParkedSetups
		// if cancellation beats the local transaction.
		a.work.Go(func() {
			ctx, cancel := context.WithTimeout(a.lifetime, setupCancellationTimeout)
			defer cancel()
			err := a.deps.stopSetup(ctx, pairing.receipt, relaysetup.AbandonPairing)
			a.deps.log("host.parked_pairing_cleanup", map[string]any{
				"operation_id": shareID, "pairing_id": id, "error": errorText(err),
			})
			if err == nil || errors.Is(err, relaysetup.ErrRevocationPending) || errors.Is(err, relaysetup.ErrDamagedSetup) || errors.Is(err, relaysetup.ErrSetupSuperseded) {
				return
			}
			// A failed local transaction has no durable revocation yet. Preserve
			// the original stop intent for shutdown unless a retry superseded it.
			a.mu.Lock()
			defer a.mu.Unlock()
			if _, exists := a.pairings[id]; !exists {
				pairing.onExit = relaysetup.AbandonPairing
				a.pairings[id] = pairing
			}
		})
	}
}

// All setup attempts and explicit abandonments have joined before shutdown.
func (a *Application) releaseParkedSetups() {
	if len(a.pairings) == 0 {
		return
	}
	// Run each parked pairing with its own short timeout so an unreachable
	// console cannot starve sibling local cleanup or stall application exit.
	var wg sync.WaitGroup
	for id, pairing := range a.pairings {
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(context.Background(), shutdownReleaseTimeout)
			defer cancel()
			if err := a.deps.stopSetup(ctx, pairing.receipt, pairing.onExit); err != nil {
				a.deps.log("host.setup_release_failed", map[string]any{
					"pairing_id": id, "reason": pairing.onExit, "error": errorText(err),
				})
			}
		})
	}
	wg.Wait()
	a.pairings = nil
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
