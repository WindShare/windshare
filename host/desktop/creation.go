package desktop

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"time"

	"github.com/windshare/windshare/adapters/filesystem"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/relayconfig"
	"github.com/windshare/windshare/engine/relayprofile"
)

func (a *Application) create(request Request) error {
	if a.closing {
		return engine.ErrClosed
	}
	if !validOperation(request.OperationID) {
		return errors.New("operation_id must contain 1–128 bytes")
	}
	paths := make([]string, len(request.Paths))
	for i, path := range request.Paths {
		if path == "" {
			return errors.New("selection contains an empty path")
		}
		absolute, err := filepath.Abs(path)
		if err != nil {
			return err
		}
		paths[i] = absolute
	}
	op, err := a.registerOperation(request.OperationID, paths, request.Relays, "")
	if err == nil && op != nil {
		a.admit(op)
	}
	return err
}

func (a *Application) registerOperation(id string, paths, relays []string, sourceID string) (*operation, error) {
	if a.closing {
		return nil, engine.ErrClosed
	}
	if !validOperation(id) {
		return nil, errors.New("operation_id must contain 1–128 bytes")
	}
	if previous, ok := a.operations[id]; ok {
		if previous.paths != nil && (!slices.Equal(previous.paths, paths) || !slices.Equal(previous.requestedRelays, relays) || previous.sourceOperationID != sourceID) {
			return nil, errors.New("operation_id already belongs to another selection")
		}
		return nil, nil
	}
	if len(paths) == 0 {
		return nil, errors.New("select at least one file or folder")
	}
	if len(a.operations) >= maximumOperations {
		return nil, errors.New("application operation limit reached; restart after stopping shares")
	}
	relays = slices.Clone(relays)
	op := &operation{id: id, paths: slices.Clone(paths), requestedRelays: relays, explicitRelays: relays, sourceOperationID: sourceID, createdAt: time.Now()}
	a.operations[op.id] = op
	return op, nil
}

type resumeAction uint8

const (
	resumeWithCurrentSelection resumeAction = iota
	resumeWithSavedSettings
)

func (a *Application) resume(id string, action resumeAction) error {
	if a.closing {
		return engine.ErrClosed
	}
	op, ok := a.operations[id]
	if !ok {
		return errors.New("creation operation not found")
	}
	// A replay can arrive after the share has started or been cancelled.
	if !waitingForAdmission(op.phase) || (a.setup.OperationID == id && a.setup.busy()) {
		return nil
	}
	if action == resumeWithSavedSettings {
		op.explicitRelays = nil
		a.deps.log("host.share_using_saved_settings", map[string]string{"operation_id": id})
	}
	a.admit(op)
	return nil
}

func (a *Application) admit(op *operation) {
	a.admitAfter(op, nil)
}

func (a *Application) admitAfter(op *operation, previous <-chan struct{}) {
	ctx, cancel := context.WithCancelCause(context.Background())
	op.phase, op.cancel = admission{}, cancel
	// The admission intent fixes the capture interval. A queued or retried
	// connection cannot join a later recording by keeping an old sink.
	trace := a.deps.senderTrace.captureSink()
	a.work.Go(func() {
		if previous != nil {
			select {
			case <-previous:
			case <-ctx.Done():
				a.completeAdmission(ctx, op, terminal{})
				return
			}
		}
		a.runAdmission(ctx, op, trace)
	})
}

func (a *Application) runAdmission(ctx context.Context, op *operation, trace diagnostics.Sink) {
	if ctx.Err() != nil {
		a.completeAdmission(ctx, op, terminal{})
		return
	}
	a.completeAdmission(ctx, op, a.prepareAdmission(ctx, op, trace))
}

var errFrontendRequired = errors.New("configure a receiver website before sharing")

func (a *Application) prepareAdmission(ctx context.Context, op *operation, trace diagnostics.Sink) operationPhase {
	config, err := a.deps.load()
	if err != nil {
		return configurationBlocked(blockingSettingsUnavailable, err)
	}
	intent, err := relayconfig.ShareIntent(config, op.explicitRelays)
	if err != nil {
		if relayconfig.NeedsMountReview(err) {
			return configurationBlocked(blockingRelayReviewRequired, err)
		}
		return configurationBlocked(blockingConfigurationRequired, err)
	}
	if blocked := a.validateFrontendAdmission(op.id, config.FrontURL, intent); blocked != nil {
		return blocked
	}
	if ctx.Err() != nil {
		return terminal{}
	}
	task, err := a.deps.start(ctx, engine.ShareRequest{
		IdlePolicy: engine.DesktopShareIdlePolicy(),
		Source:     filesystem.ShareSource(op.paths), RelayIntent: intent, TURNServices: config.TURNServices, Frontend: config.FrontURL, Diagnostics: trace,
	})
	if task != nil {
		return running{task: task, frontURL: config.FrontURL, selectedRelays: intent.Mode() != relayprofile.Planned}
	}
	if err == nil {
		err = errors.New("engine returned no share task")
	}
	if errors.Is(err, engine.ErrNetworkUnavailable) {
		return networkBlocked(err)
	}
	return terminal{result: Completion{Outcome: OutcomeFailed, StopReason: NoStopReason, Error: errorText(err)}, error: engineFailure("creation_failed", err)}
}

func (a *Application) validateFrontendAdmission(operationID, explicitFrontend string, intent relayprofile.Intent) operationPhase {
	frontend := explicitFrontend
	if frontend == "" {
		frontend = a.deps.defaultFrontend
	}
	if frontend == "" {
		// On a fresh unprovisioned build without relays or a built-in frontend,
		// surface relay/network setup first so adding a relay can also expose
		// its advertised receiver website before prompting for one.
		if intent.Mode() == relayprofile.Planned && len(intent.Candidates()) == 0 && a.deps.networkUnavailability != nil {
			if unavailable := a.deps.networkUnavailability(); unavailable != nil {
				return networkBlocked(unavailable)
			}
		}
		a.deps.log("host.share_frontend_required", map[string]string{"operation_id": operationID})
		return configurationBlocked(blockingFrontendRequired, errFrontendRequired)
	}
	if err := relayconfig.ValidateFrontURL(frontend); err != nil {
		return configurationBlocked(blockingFrontendRequired, err)
	}
	return nil
}

func admissionStopReason(cause error) StopReason {
	switch {
	case cause == nil:
		return NoStopReason
	case errors.Is(cause, engine.ErrApplicationClosed):
		return ApplicationClosed
	default:
		return Cancelled
	}
}

func (a *Application) completeAdmission(ctx context.Context, op *operation, phase operationPhase) {
	a.mu.Lock()
	defer a.mu.Unlock()
	op.phase = phase
	// The context retains the first cause even if shutdown followed a user cancellation.
	reason := admissionStopReason(context.Cause(ctx))
	if current, ok := phase.(running); ok {
		switch reason {
		case ApplicationClosed:
			current.task.StopForShutdown()
		case Cancelled:
			current.task.Cancel()
		}
		a.deps.log("host.share_created", map[string]string{"operation_id": op.id, "task_id": string(current.task.ID())})
		a.readers.Add(1)
		go a.observe(op.id, current.task)
	} else {
		if reason != NoStopReason {
			op.phase = terminal{result: Completion{Outcome: OutcomeCancelled, StopReason: reason}}
		}
		op.cancel(nil)
		op.cancel = nil
	}
	a.snapshotLocked()
}

// A repeat owns a new identity and eventual engine task. The source remains a
// retained terminal result; replaying either command cannot resurrect that task.
func (a *Application) repeat(request Request) error {
	source, ok := a.operations[request.SourceOperationID]
	if !ok {
		return errors.New("source creation operation not found")
	}
	view := projectShare(source)
	// Stopping shares have already sealed local admission and only finish
	// background relay deregistration. A repeat creates a fresh share identity,
	// so it never conflicts with the retiring task.
	if !view.State.ended() {
		return errors.New("stop the existing share before sharing again")
	}
	op, err := a.registerOperation(request.OperationID, source.paths, source.explicitRelays, source.id)
	if err != nil || op == nil {
		return err
	}
	switch {
	case view.Authorization == nil:
		a.admit(op)
	case view.Authorization.Kind == engine.ShareOfficialAuthorization:
		rejectedGrant := a.officialFailureGrantLocked(source)
		currentGrant := a.currentOfficialGrantLocked()
		if currentGrant.ready && currentGrant != rejectedGrant {
			a.deps.log("host.share_official_authorization_resumed", map[string]string{
				"operation_id":        op.id,
				"source_operation_id": source.id,
				"trigger":             "account_already_updated",
			})
			a.admit(op)
		} else {
			op.phase = awaitingAuthorization{authority: *view.Authorization, rejectedGrant: currentGrant}
		}
	default:
		op.phase = awaitingAuthorization{authority: *view.Authorization}
	}
	a.deps.log("host.share_repeated", map[string]string{"operation_id": op.id, "source_operation_id": source.id})
	return nil
}

func (a *Application) switchRelay(id, relayURL string, loaded *relayconfig.Preferences, loadErr error) error {
	if a.closing {
		return engine.ErrClosed
	}
	op, ok := a.operations[id]
	if !ok {
		return errors.New("creation operation not found")
	}
	var active *running
	switch current := op.phase.(type) {
	case running:
		state := current.task.Snapshot()
		if state.State != engine.TaskRunning || state.Startup != engine.ShareAwaitingAuthorization {
			return nil
		}
		active = &current
	case awaitingAuthorization:
		if a.setup.OperationID == id && a.setup.busy() {
			return nil
		}
	default:
		// Replays after admission or cancellation and stale clicks on other phases are no-ops.
		return nil
	}
	if loadErr != nil {
		return loadErr
	}
	if loaded != nil {
		a.preferences = *loaded
	}
	if !slices.ContainsFunc(a.preferences.Relays, func(relay relayconfig.RelayView) bool { return relay.URL == relayURL }) {
		if loaded != nil {
			a.snapshotLocked()
		}
		return errors.New("choose a saved relay")
	}
	var previousTaskID string
	var previousDone <-chan struct{}
	if active != nil {
		// Readiness and cancellation are decided by the task. A stale click must
		// never withdraw a link even if it was published after the snapshot above.
		if !active.task.CancelBeforeReady() {
			return nil
		}
		op.cancel(nil)
		previousTaskID = string(active.task.ID())
		previousDone = active.task.Done()
	}
	// Only this operation opts into the relay. A replay of Create still uses
	// the original request identity, while retries retain this explicit choice.
	op.explicitRelays = []string{relayURL}
	a.admitAfter(op, previousDone)
	fields := map[string]string{"operation_id": op.id, "relay_origin": endpointOrigin(relayURL)}
	if previousTaskID != "" {
		fields["previous_task_id"] = previousTaskID
	}
	a.deps.log("host.share_switching_relay", fields)
	return nil
}
