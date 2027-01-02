package engine

import (
	"context"
	"slices"
	"time"

	"github.com/windshare/windshare/core/session/turngrant"

	"github.com/windshare/windshare/engine/relayconfig"
	"github.com/windshare/windshare/engine/turnissuer"

	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/link"
	"github.com/windshare/windshare/core/liveshare"
	"github.com/windshare/windshare/engine/internal/nativeconnectivity"
	"github.com/windshare/windshare/engine/internal/networkruntime"
	"github.com/windshare/windshare/engine/internal/pairing"
	"github.com/windshare/windshare/engine/internal/share"
	"github.com/windshare/windshare/engine/internal/task"
	"github.com/windshare/windshare/engine/networkconfig"
	"github.com/windshare/windshare/engine/relayprofile"
)

var ErrInvalidShareChunkSize = share.ErrInvalidChunkSize

type ShareIdlePolicy = share.IdlePolicy
type ShareIdleStatus = share.IdleStatus

func DesktopShareIdlePolicy() ShareIdlePolicy { return share.DesktopIdlePolicy() }

func RequestedShareIdlePolicy(timeout time.Duration, intent relayprofile.Intent) (ShareIdlePolicy, error) {
	return share.RequestedIdlePolicy(timeout, intent.Mode() == relayprofile.Planned)
}

type ShareRequest struct {
	IdlePolicy   ShareIdlePolicy
	TURNServices []relayconfig.TURNService
	Source       liveshare.FileSourceFactory
	RelayIntent  relayprofile.Intent
	Frontend     string
	ChunkSize    uint32
	Diagnostics  diagnostics.Sink
}
type ShareRelayCandidate = relayprofile.Registration
type ShareResult = share.Result
type ShareReady struct {
	Capability          link.Link
	SelectedRootSummary liveshare.SelectedRootSummary
	RelayOrigin         RelayOrigin
	FrozenCandidates    []networkconfig.Candidate
	InitialAdmissions   []string
	Frontend            string
	// AlternateFrontend is set only when the share uses a built-in network
	// frontend and another distinct built-in entry exists for the same share.
	AlternateFrontend string
	Decision          networkconfig.Decision
}
type ShareTask struct {
	*Task[ShareResult]
	controller  *share.Controller
	pickups     *pairing.Pool
	relayIntent relayprofile.Intent
	selection   networkruntime.Selection
}

// Planning can bootstrap a network before a task exists. Overlap its activity
// with task admission so a concurrent completion cannot put discovery to sleep.
func (engine *Engine) beginSharePlan(ctx context.Context) (func(), error) {
	engine.mu.Lock()
	defer engine.mu.Unlock()
	if engine.closing {
		return nil, ErrClosed
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	engine.acquireRefreshDemandLocked()
	return func() {
		engine.mu.Lock()
		engine.releaseRefreshDemandLocked()
		engine.mu.Unlock()
	}, nil
}

func (engine *Engine) StartShare(ctx context.Context, request ShareRequest) (*ShareTask, error) {
	if ctx == nil {
		return nil, share.ErrConfiguration
	}
	finishPlan, err := engine.beginSharePlan(ctx)
	if err != nil {
		return nil, err
	}
	defer finishPlan()
	selection, err := engine.network.Plan(ctx, request.RelayIntent, request.Frontend)
	if err != nil {
		return nil, err
	}
	sources, err := turnissuer.SelectSources(request.TURNServices, selection.Relays, request.RelayIntent.Candidates())
	if err != nil {
		selection.ReleaseAuthorization()
		return nil, err
	}
	controller := share.NewController()
	execution := share.Request{IdlePolicy: request.IdlePolicy, Network: selection.Plan.NetworkCandidates(), Discovery: selection.Discovery, Attribution: selection.Attribution,
		Source: request.Source, Relays: selection.Relays, Standby: selection.Standby, ChunkSize: request.ChunkSize, Diagnostics: request.Diagnostics}
	admissions := relayset.NewNetworkAdmissions(selection.Plan, engine.config.Clock, engine.network.ServerRetryAt)
	injected := engine.config.Share
	pollNetwork := injected.PollNetwork
	if pollNetwork == nil {
		pollNetwork = engine.networkState.WatchEgress
	}
	dependencies := share.Dependencies{
		Controller: controller, RevisionCapacity: engine.revisions,
		Routes:        &selection,
		CatalogBudget: engine.catalog, CacheBudget: engine.cache, Connectivity: engine.connectivity,
		Prepare: injected.Prepare, PollNetwork: pollNetwork,
		Attempts: admissions.Control, Clock: engine.config.Clock,
		RelayControls: &engine.senderControls,
		ICEPool:       engine.network.ICEPool, SleepInhibitor: engine.config.SleepInhibitor,
	}
	if injected.Relays != nil {
		dependencies.Relays = func(ctx context.Context, _ []string, _ relayset.SenderFactory) (share.Relays, error) {
			return injected.Relays(ctx, slices.Clone(execution.Relays))
		}
	}
	if injected.Peers != nil {
		dependencies.Peers = func(nativeconnectivity.SenderConfig) (share.Peers, error) { return injected.Peers() }
	}
	current, err := startWorkflow(engine, ctx, "share", request.Diagnostics, func(ctx context.Context, control task.Control) task.Completion[share.Result] {
		defer selection.ReleaseAuthorization()
		issuer := sources.Open(ctx, turnissuer.Options{Trace: turngrant.Trace{Sink: control.Diagnostics}})
		defer issuer.Close()
		dependencies.TURNProvider = issuer
		control.Diagnostics.Record(selection)
		dependencies.ObserveAttempt = engine.network.Observer(selection, control.Diagnostics)
		if control.Diagnostics.Enabled() {
			admissions.Observe(func(value relayset.Admission) {
				if control.Diagnostics.Enabled() {
					control.Diagnostics.Emit(networkruntime.AdmissionRecord(value))
				}
			})
		}
		if injected.Relays == nil {
			dependencies.Relays = share.PlannedRelays(selection.Plan, selection.SenderStartup(admissions, control.Diagnostics))
		}
		dependencies.Control = control
		if engine.config.Network != nil {
			dependencies.SetRefreshDemand = func(active bool) {
				engine.setTaskRefreshDemand(control.ID, active)
			}
		}
		execution.Diagnostics = control.Diagnostics
		return share.Run(ctx, execution, dependencies)
	})
	if err != nil {
		selection.ReleaseAuthorization()
		return nil, err
	}
	return &ShareTask{Task: current, controller: controller, selection: selection, pickups: &engine.pickups, relayIntent: request.RelayIntent}, nil
}

// Ready waits for the first relay registration and local session admission to
// start. No receiver, P2P connection, or directory scan is required. The retained
// result is a startup milestone, not a live availability check; canceling this
// wait does not stop the share. Call StopShare and Wait to stop and join its work.
func (current *ShareTask) Ready(ctx context.Context) (ShareReady, error) {
	value, err := current.controller.Ready(ctx)
	if err != nil {
		return ShareReady{}, err
	}
	return current.projectReady(value)
}

func (current *ShareTask) projectReady(value share.Ready) (ShareReady, error) {
	origin, err := relayOriginFromEndpoint(value.RelayEndpoint)
	if err != nil {
		return ShareReady{}, err
	}
	decision := current.selection.Decision
	decision.Candidates = value.FrozenCandidates
	decision.Filters = slices.Clone(decision.Filters)
	return ShareReady{Capability: value.Capability, SelectedRootSummary: value.SelectedRootSummary, RelayOrigin: origin,
		FrozenCandidates: slices.Clone(decision.Candidates), InitialAdmissions: slices.Clone(value.Registrations.Admitted),
		Frontend: current.selection.Frontend, AlternateFrontend: current.selection.AlternateFrontend, Decision: decision}, nil
}

// CancelBeforeReady reserves cancellation of an unpublished attempt. Once a
// link is ready, only the ordinary share stop operation can withdraw it.
func (current *ShareTask) CancelBeforeReady() bool {
	return current.controller.CancelBeforeReady(current.Cancel)
}

func (current *ShareTask) IdleStatus() ShareIdleStatus {
	return current.controller.IdleStatus()
}

func (current *ShareTask) ExtendIdleTimeout(timeout time.Duration) error {
	return current.controller.ExtendIdleTimeout(timeout)
}

func (current *ShareTask) StopShare() { current.current.Stop(task.ShareStopped) }

// StopForShutdown withdraws a share while the application still needs the engine
// for other cleanup (for example, revoking an unfinished relay enrollment).
// Engine.Close retains responsibility for joining the task.
func (current *ShareTask) StopForShutdown() { current.current.Stop(task.ApplicationClosed) }
