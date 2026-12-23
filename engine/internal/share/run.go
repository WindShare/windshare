package share

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/windshare/windshare/engine/relayprofile"

	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/liveshare"

	sendersession "github.com/windshare/windshare/core/session/sendersession"
	"github.com/windshare/windshare/engine/internal/nativeconnectivity"
	"github.com/windshare/windshare/engine/internal/task"
	v2 "github.com/windshare/windshare/relay/protocol/v2"
)

const stoppedMessage = "Sender stopped"

// Run returns only after every borrower has released source and key authority.
func Run(ctx context.Context, request Request, dependencies Dependencies) task.Completion[Result] {
	d := dependencies.normalized()
	d.Control.Diagnostics = request.Diagnostics
	if ctx == nil || d.Controller == nil || d.Control.Now == nil || d.Control.Random == nil || d.Control.CleanupContext == nil {
		if d.Controller != nil {
			d.Controller.finish(ErrConfiguration)
		}
		return task.Completion[Result]{Outcome: task.OutcomeFailed, FailureClass: task.FailureLocal, Err: ErrConfiguration}
	}
	started := d.Control.Now()
	o := newObservations(d.Control, request)
	o.bindController(d.Controller)
	resourceContext, cancelResources := context.WithCancel(context.WithoutCancel(ctx))
	active := &activeShare{dependencies: d, observations: o, cancelResources: cancelResources}
	class, operationErr := active.run(ctx, resourceContext, request)
	cleanupClass, cleanupErr := active.close()
	settlement := settleShareLifecycle(shareTriggerAfterServe(context.Cause(ctx), operationErr), context.Cause(ctx), operationErr, cleanupErr)
	runErr := settlement.serve.failure
	cleanupErr = settlement.stop.failure
	if cleanupErr == nil {
		cleanupClass = task.FailureNone
	}
	if runErr == nil && cleanupErr != nil {
		class = cleanupClass
	}
	outcome := task.OutcomeStopped
	if runErr != nil || cleanupErr != nil {
		outcome = task.OutcomeFailed
	} else {
		class = task.FailureNone
		if task.Reason(ctx) == task.Cancelled || task.Reason(ctx) == task.ApplicationClosed {
			outcome = task.OutcomeCancelled
		}
	}
	result := Result{Elapsed: max(d.Control.Now().Sub(started), 0), Ready: active.ready}
	finishErr := runErr
	if finishErr == nil && !active.ready {
		finishErr = context.Cause(ctx)
	}
	if finishErr == nil {
		finishErr = cleanupErr
	}
	d.Controller.finish(finishErr)
	d.Control.NotifyStateChanged()
	return task.Completion[Result]{Value: result,
		Outcome: outcome, FailureClass: class, Err: runErr,
		CleanupError: cleanupErr, CleanupClass: cleanupClass}
}

type publicationAvailabilityGate struct {
	mu          sync.Mutex
	frozen      bool
	seq         uint64
	hasLatest   bool
	latest      relayset.SenderAvailability
	hasEmitted  bool
	lastEmitted relayset.SenderAvailability
}

// observe holds g.mu across non-blocking leaf notifications so emission order
// stays causal. Pre-publication updates emit immediately; EverReady transitions
// wait until publication freezes link candidates so retired routes never flicker
// in CLI observations or desktop snapshots.
func (g *publicationAvailabilityGate) observe(
	status relayset.SenderStatus,
	statusChanged, availabilityChanged bool,
	notifyState func(),
	emit func(relayset.SenderAvailability),
) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if availabilityChanged {
		g.latest, g.hasLatest = status.Availability, true
		g.seq++
	}
	if status.Availability.EverReady && !g.frozen {
		return
	}
	if statusChanged && notifyState != nil {
		notifyState()
	}
	if availabilityChanged && (!g.hasEmitted || g.lastEmitted != status.Availability) {
		g.lastEmitted, g.hasEmitted = status.Availability, true
		emit(status.Availability)
	}
}

func (g *publicationAvailabilityGate) sequence() uint64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.seq
}

// release lifts the pre-freeze availability gate and emits the frozen snapshot
// once; the caller's subsequent Controller.publish / Run finish emits the
// matching StateChanged notification for desktop snapshots.
func (g *publicationAvailabilityGate) release(seqBeforeRead uint64, current relayset.SenderAvailability, emit func(relayset.SenderAvailability)) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.frozen = true
	// Prefer g.latest only if an ObserveStatus callback raced after the
	// post-freeze Status() read; otherwise emit current directly.
	if g.hasLatest && g.seq != seqBeforeRead {
		current = g.latest
	}
	if !g.hasEmitted || g.lastEmitted != current {
		g.lastEmitted, g.hasEmitted = current, true
		emit(current)
	}
}

type activeShare struct {
	dependencies    Dependencies
	observations    *observations
	prepared        Prepared
	relays          Relays
	availability    publicationAvailabilityGate
	peers           Peers
	factory         SessionFactory
	sleep           *sleepGuard
	server          *sessionServer
	cancelResources context.CancelFunc
	networkDone     chan struct{}
	ready           bool
}

func (s *activeShare) run(ctx, resourceContext context.Context, request Request) (task.FailureClass, error) {
	d, o := s.dependencies, s.observations
	if request.ChunkSize != 0 && !catalog.ValidChunkSize(request.ChunkSize) {
		return task.FailureUsage, fmt.Errorf("%w: %d; use 0 for the default or a power of two from %d to %d bytes",
			ErrInvalidChunkSize, request.ChunkSize, catalog.MinChunkSize, catalog.MaxChunkSize)
	}
	all := slices.Concat(request.Relays, request.Standby)
	urls, err := relayprofile.RegistrationURLs(all)
	if err != nil || len(request.Relays) > relayset.MaximumEndpoints {
		return task.FailureUsage, errors.Join(ErrConfiguration, err)
	}
	urls = urls[:len(request.Relays)]
	candidates := make(map[string]relayprofile.Registration, len(all))
	for _, candidate := range all {
		candidates[candidate.PublicURL] = candidate
	}
	config := liveshare.SenderConfig{
		Source: o.sourceFactory(request.Source), Relays: urls, ChunkSize: request.ChunkSize,
		Random: d.Control.Random, Now: d.Control.Now,
		RootPrefetchTracer: o,
		RevisionCapacity:   d.RevisionCapacity, CatalogBudget: d.CatalogBudget, CacheBudget: d.CacheBudget,
	}
	if d.Control.Diagnostics.Enabled() {
		config.RevisionTracer = o
		config.CapacityTracer = o
	}
	s.prepared, err = d.Prepare(ctx, config)
	if err != nil {
		return task.FailureUsage, err
	}
	if s.prepared == nil {
		return task.FailureLocal, ErrConfiguration
	}
	if err := s.prepared.AuthorizeRegistration(); err != nil {
		return task.FailureLocal, err
	}
	s.relays, err = d.Relays(resourceContext, urls, func(ctx context.Context, url string) (relayset.SenderEndpoint, error) {
		candidate, ok := candidates[url]
		if !ok {
			return nil, ErrConfiguration
		}
		if route := candidate.Community; route != nil {
			if err := route.Check(ctx); err != nil {
				return nil, err
			}
			// Publication freezes verified community routes by retiring unverified
			// ones; avoid flipping Ready or preparing a lifecycle after retirement.
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			route.Ready.Store(true)
		}
		return prepareRelay(s.prepared, candidate, d, o)
	})
	if err != nil {
		return task.FailureNetwork, err
	}
	if s.relays == nil {
		return task.FailureLocal, ErrConfiguration
	}
	if status, ok := s.relays.(interface {
		Status() relayset.SenderStatus
		ObserveStatus(func(relayset.SenderStatus))
	}); ok {
		d.Controller.bindRelayStatus(status.Status)
		// ObserveStatus serializes callbacks under the relay set's lock, so
		// previous requires no separate mutex; keep this callback non-blocking
		// and non-reentrant (leaf notifications only).
		var previous relayset.SenderStatus
		emitAvailability := func(availability relayset.SenderAvailability) {
			o.emit(Observation{RelayAvailability: &availability})
		}
		status.ObserveStatus(func(value relayset.SenderStatus) {
			statusChanged := value != previous
			availabilityChanged := value.Availability != previous.Availability
			if statusChanged || availabilityChanged {
				s.availability.observe(value, statusChanged, availabilityChanged, d.Control.NotifyStateChanged, emitAvailability)
			}
			previous = value
		})
	}
	s.networkDone = make(chan struct{})
	go func() {
		defer close(s.networkDone)
		d.PollNetwork(resourceContext, s.relays.Wake)
	}()
	if err := s.relays.WaitReady(ctx); err != nil {
		return task.FailureNetwork, err
	}
	return s.serve(ctx, resourceContext, urls, candidates)
}

func (s *activeShare) serve(ctx, resourceContext context.Context, initial []string, candidates map[string]relayprofile.Registration) (task.FailureClass, error) {
	d, o := s.dependencies, s.observations
	endpoint, err := v2.NormalizeRelayEndpoint(s.relays.ReadyRelayURL())
	if err != nil {
		return task.FailureLocal, err
	}
	s.peers, err = d.Peers(nativeconnectivity.SenderConfig{
		Trace: d.Control.Diagnostics, Capacity: d.Connectivity, TURNProvider: d.TURNProvider,
		ICEPool: d.ICEPool,
		Now:     d.Control.Now, Diagnostics: d.Control.Diagnostics.Enabled(), ObserveChannel: o.attachChannel,
	})
	if native, ok := s.peers.(nativePeers); ok {
		o.attachPeers(native.Factory)
	}
	if err != nil {
		return task.FailureLocal, err
	}
	if s.peers == nil {
		return task.FailureLocal, ErrConfiguration
	}
	s.sleep = newSleepGuard(d.SleepInhibitor, d.Control.Diagnostics)
	config := o.runtimeConfig(s.relays, s.peers, s.sleep)
	var activity *shareActivity
	if d.SetRefreshDemand != nil {
		activity = &shareActivity{now: d.Control.Now, setDemand: d.SetRefreshDemand, diagnostics: d.Control.Diagnostics}
		config.AccessActivity = activity
	}
	s.factory, err = s.prepared.NewRuntimeFactory(config)
	if err != nil {
		return task.FailureLocal, err
	}
	if s.factory == nil {
		return task.FailureLocal, ErrConfiguration
	}
	if err := ctx.Err(); err != nil {
		return task.FailureNone, context.Cause(ctx)
	}
	// Admission belongs to the share lifetime, so callers need no presentation
	// acknowledgement to make a returned capability usable.
	s.server = startSessionServer(resourceContext, s.factory, s.relays, o)
	registrations := s.freezePublishedRegistrations(initial, candidates)
	if status, ok := s.relays.(interface{ Status() relayset.SenderStatus }); ok {
		seqBefore := s.availability.sequence()
		current := status.Status().Availability
		s.availability.release(seqBefore, current, func(availability relayset.SenderAvailability) {
			o.emit(Observation{RelayAvailability: &availability})
		})
	}
	if !d.Controller.publish(Ready{Capability: s.prepared.Capability(), SelectedRootSummary: s.prepared.SelectedRootSummary(), RelayEndpoint: endpoint, Registrations: registrations}) {
		return task.FailureNone, context.Cause(ctx)
	}
	s.ready = true
	var idleCheck <-chan time.Time
	if activity != nil {
		idleCheck = activity.published()
		defer activity.stop()
	}
	o.emit(Observation{Milestone: ShareReady})
	d.Control.NotifyStateChanged()
	// Optional warming follows readiness and retains its own bounded background
	// work. A slow scan or a caller that never displays the link cannot hold Ready.
	if ctx.Err() == nil {
		s.prepared.StartRootPrefetch()
	}
	for {
		select {
		case <-ctx.Done():
			return task.FailureNone, context.Cause(ctx)
		case err := <-s.server.done:
			s.server.result, s.server.received = err, true
			return task.FailureNetwork, err
		case <-idleCheck:
			activity.checkIdle()
		}
	}
}

func ineligibleShareRoutes(candidates map[string]relayprofile.Registration) map[string]bool {
	var ineligible map[string]bool
	for url, candidate := range candidates {
		if candidate.Authorization != nil && !candidate.Authorization.EligibleForShare() {
			if ineligible == nil {
				ineligible = make(map[string]bool)
			}
			ineligible[url] = true
		}
	}
	return ineligible
}

func (s *activeShare) freezePublishedRegistrations(initial []string, candidates map[string]relayprofile.Registration) relayset.SenderRegistrations {
	if source, ok := s.relays.(interface {
		FreezeRegistrations(keep func(string) bool) relayset.SenderRegistrations
	}); ok {
		// Evaluate account/directory eligibility outside Sender.mu so the keep
		// predicate stays strictly leaf-level and non-blocking under Sender.mu.
		ineligible := ineligibleShareRoutes(candidates)
		var retiredUnverified, retiredIneligible []string
		registrations := source.FreezeRegistrations(func(url string) bool {
			candidate, ok := candidates[url]
			if !ok {
				retiredUnverified = append(retiredUnverified, url)
				return false
			}
			if candidate.Community != nil && !candidate.Community.Ready.Load() {
				retiredUnverified = append(retiredUnverified, url)
				return false
			}
			if ineligible[url] {
				retiredIneligible = append(retiredIneligible, url)
				return false
			}
			return true
		})
		emitRetiredRoutesDiagnostic(s.dependencies.Control.Diagnostics, "share_publication_retired_unverified_routes", retiredUnverified)
		emitRetiredRoutesDiagnostic(s.dependencies.Control.Diagnostics, "share_publication_retired_ineligible_routes", retiredIneligible)
		return registrations
	}
	if source, ok := s.relays.(interface {
		Registrations() relayset.SenderRegistrations
	}); ok {
		return source.Registrations()
	}
	return relayset.SenderRegistrations{Candidates: initial, Admitted: []string{s.relays.ReadyRelayURL()}}
}

func emitRetiredRoutesDiagnostic(sink diagnostics.Sink, event string, retired []string) {
	if len(retired) == 0 || !sink.Enabled() {
		return
	}
	slices.Sort(retired)
	items := make([]diagnostics.Value, len(retired))
	for i, url := range retired {
		items[i] = diagnostics.Text(url)
	}
	sink.Emit(diagnostics.New(event, diagnostics.Fields{
		"retired_relays": diagnostics.Array(items...),
	}))
}

func (s *activeShare) close() (task.FailureClass, error) {
	d, o := s.dependencies, s.observations
	var networkError, localError error
	o.emit(Observation{Milestone: ShareStopping})
	if s.factory != nil {
		cleanup, cancel := d.Control.CleanupContext()
		stopErr := stopFactoryWithin(cleanup, s.factory, stoppedMessage)
		cancel()
		if errors.Is(stopErr, sendersession.ErrSessionCleanup) {
			localError = errors.Join(localError, stopErr)
		} else {
			networkError = stopErr
		}
	} else if s.relays != nil {
		s.relays.StopRecovery()
		cleanup, cancel := d.Control.CleanupContext()
		networkError = s.relays.Cleanup(cleanup)
		cancel()
	}
	if s.relays != nil {
		// SenderFactory bounds its own relay-cleanup wait. Its terminal join
		// therefore does not prove the relay set's terminal worker has joined.
		// That worker already owns a bounded cleanup context; retain its result
		// and join its actual ownership before releasing source/key authority.
		networkError = errors.Join(networkError, s.relays.Cleanup(context.Background()))
	}
	s.cancelResources()
	if s.networkDone != nil {
		<-s.networkDone
	}
	if s.server != nil {
		if !s.server.received {
			s.server.result = <-s.server.done
			settled := settleShareServe(shareShutdownCallerInterrupted, context.Canceled, s.server.result)
			networkError = errors.Join(networkError, settled.failure)
		}
		s.server.workers.Wait()
	}
	s.sleep.close()
	if s.peers != nil {
		cleanup, cancel := d.Control.CleanupContext()
		localError = errors.Join(localError, s.peers.Close(cleanup))
		cancel()
	}
	if s.prepared != nil {
		localError = errors.Join(localError, s.prepared.Close())
	}
	o.emit(Observation{Milestone: ShareStopped, Failure: errors.Join(networkError, localError)})
	o.complete()
	if localError != nil {
		return task.FailureLocal, errors.Join(localError, networkError)
	}
	if networkError != nil {
		return task.FailureNetwork, networkError
	}
	return task.FailureNone, nil
}

func stopFactoryWithin(ctx context.Context, factory SessionFactory, message string) error {
	err := factory.Stop(ctx, message)
	if ctx.Err() != nil {
		// Stop already force-cancels work under its own independent timeout.
		// Joining that same worker is necessary before releasing shared keys.
		err = errors.Join(err, factory.Stop(context.Background(), message))
	}
	return err
}

type sessionServer struct {
	done     chan error
	workers  sync.WaitGroup
	result   error
	received bool
}

func startSessionServer(ctx context.Context, factory SessionFactory, relays Relays, o *observations) *sessionServer {
	server := &sessionServer{done: make(chan error, 1)}
	go func() {
		for {
			channel, err := relays.Accept(ctx)
			if err != nil {
				server.done <- err
				return
			}
			if channel == nil {
				server.done <- ErrConfiguration
				return
			}
			server.workers.Go(func() {
				admission, err := factory.AdmitChannel(ctx, channel)
				if err != nil {
					_ = channel.Close()
					return
				}
				if admission.Kind == sendersession.ChannelAttachedLane {
					return
				}
				if admission.Session == nil {
					_ = channel.Close()
					return
				}
				<-admission.Session.Done()
				admission.Session.Close()
				o.emit(Observation{Milestone: SessionRetired, Session: admission.Session.ProtocolSessionID()})
			})
		}
	}()
	return server
}
