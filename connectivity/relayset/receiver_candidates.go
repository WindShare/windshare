package relayset

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/windshare/windshare/connectivity/proxyroute"
	"github.com/windshare/windshare/core/networkendpoint"
	"github.com/windshare/windshare/core/session"
)

func mergeEndpoints(known, additional []string) ([]string, error) {
	seen := map[string]bool{}
	var endpoints []string
	for _, raw := range append(slices.Clone(known), additional...) {
		endpoint, err := networkendpoint.NormalizeRelay(raw)
		if err != nil {
			return nil, err
		}
		if !seen[endpoint.IdentityURL] {
			seen[endpoint.IdentityURL] = true
			endpoints = append(endpoints, raw)
		}
	}
	if err := validateReceiverEndpoints(endpoints); err != nil {
		return nil, err
	}
	return endpoints, nil
}

func validateReceiverCandidates(config ReceiverConfig) error {
	if len(config.Receiver.Capability.Relays) == 0 && config.Discovery != nil {
		return nil
	}
	return validateReceiverEndpoints(config.Receiver.Capability.Relays)
}

// CandidateDiscovery reads the link's cumulative additional endpoints without
// I/O. Only a missing alias keeps the discovery open across connection waves.
type CandidateDiscovery func() (additional []string, pending *PendingDiscovery)

// A resolver can offer a single probe on each wake, or explicitly schedule
// its next pass. An unscheduled probe must not poll a passive subscription.
type DiscoverySchedule struct {
	scheduled bool
	delay     time.Duration
}

// ScheduleDiscovery requests another lookup after the given delay, including
// immediately if the source has already invalidated a completed search.
func ScheduleDiscovery(delay time.Duration) DiscoverySchedule {
	return DiscoverySchedule{scheduled: true, delay: delay}
}

// An unresolved hint prevents a share-wide conclusion even when no source
// is available to resolve it.
type PendingDiscovery struct {
	// Refresh joins one shared pass. Once ready closes, existing reads may
	// still supply lanes, but this link no longer requests additional reads.
	Refresh           func(ctx context.Context, ready <-chan struct{}) error
	NetworkGeneration uint64
	Schedule          DiscoverySchedule
	Changed           <-chan struct{}
	Cause             error
}

type receiverCandidates struct {
	endpoints []string
	pending   *PendingDiscovery
	retryAt   time.Time
}

func (config ReceiverConfig) candidates() (receiverCandidates, error) {
	known := config.Receiver.Capability.Relays
	if config.Discovery == nil {
		return receiverCandidates{endpoints: slices.Clone(known)}, nil
	}
	additional, pending := config.Discovery()
	var endpoints []string
	if len(known)+len(additional) > 0 || pending == nil {
		merged, err := mergeEndpoints(known, additional)
		if err != nil {
			return receiverCandidates{}, err
		}
		endpoints = merged
	}
	snapshot := receiverCandidates{endpoints: endpoints, pending: pending}
	if pending != nil && pending.Schedule.delay > 0 {
		snapshot.retryAt = config.Clock.Now().Add(pending.Schedule.delay)
	}
	return snapshot, nil
}

func (c receiverCandidates) discoveryPending() bool {
	return c.pending != nil && (c.pending.Refresh != nil || c.pending.Schedule.scheduled || c.pending.Changed != nil)
}

func (c receiverCandidates) refreshDue() bool {
	return c.pending != nil && c.pending.Refresh != nil && c.retryAt.IsZero()
}

func (c receiverCandidates) searchRequested() bool {
	return c.refreshDue() && c.pending.Schedule.scheduled
}

func (receiver *Receiver) candidateSnapshot() receiverCandidates {
	receiver.mu.Lock()
	defer receiver.mu.Unlock()
	return receiver.candidates
}

func (receiver *Receiver) expandCandidates(current receiverCandidates) {
	var last error
	defer func() { receiver.finishInitial("", last) }()
	for attempt := uint32(0); current.discoveryPending() && receiver.initialCtx.Err() == nil; attempt++ {
		if current.refreshDue() {
			previous := current
			current, last = receiver.refreshCandidates(current)
			if !current.discoveryPending() || receiver.initialCtx.Err() != nil {
				return
			}
			// Only the source knows whether the previous miss still applies.
			if current.searchRequested() {
				if !receiver.resumeJoin() {
					return
				}
				receiver.traceDiscoveryResumed(previous, current)
				continue
			}
		}
		// A failed directory lookup cannot strand independent, resolved routes
		// behind a passive subscription to unchanged proxy settings.
		if proxyroute.OnlyFailure(current.pending.Cause).RequiresAction() {
			last = current.pending.Cause
			return
		}
		// A standalone race can observe a change while a dial is pending,
		// but a passive subscription must not keep a failed race open.
		if receiver.window == nil {
			receiver.finishInitial("", last)
		}
		if !receiver.waitForDiscovery(current, attempt) || !receiver.resumeJoin() {
			return
		}
		previous := current
		current, last = receiver.updateCandidates(current)
		if last != nil {
			return
		}
		receiver.traceDiscoveryResumed(previous, current)
	}
}

func (receiver *Receiver) waitForDiscovery(current receiverCandidates, attempt uint32) bool {
	if !current.retryAt.IsZero() {
		return receiver.waitInitial(current.retryAt.Sub(receiver.config.Clock.Now()), current.pending.Changed) == nil
	}
	if changed := current.pending.Changed; changed != nil {
		// A zero delay is not permission to poll a directory that can notify us.
		select {
		case <-receiver.initialCtx.Done():
			return false
		case <-changed:
			return true
		}
	}
	if receiver.window == nil {
		return false
	}
	// Resolvers with neither a deadline nor a notification source share
	// the bounded retry policy, never the scheduling of any particular dial.
	pace := receiver.config.recovery.retryPace(receiver.window.started, attempt)
	return receiver.waitInitial(pace.delay, nil) == nil
}

func (receiver *Receiver) refreshCandidates(before receiverCandidates) (receiverCandidates, error) {
	// Each snapshot can race the other dials immediately. Wait for the
	// outstanding read even after publication so a late route can attach.
	ctx, cancel := context.WithCancel(receiver.ctx)
	defer cancel()
	done := make(chan error, 1)
	refresh := before.pending.Refresh
	receiver.workers.Go(func() { done <- refresh(ctx, receiver.ready) })
	for {
		var refreshErr error
		var finished bool
		select {
		case refreshErr = <-done:
			finished = true
		case <-before.pending.Changed:
		case <-ctx.Done():
			return receiverCandidates{}, ctx.Err()
		}
		after, err := receiver.updateCandidates(before)
		if err != nil {
			return receiverCandidates{}, errors.Join(refreshErr, err)
		}
		if after.pending == nil {
			return after, nil
		}
		if finished {
			return after, refreshErr
		}
		before = after
	}
}

func (receiver *Receiver) updateCandidates(before receiverCandidates) (receiverCandidates, error) {
	after, err := receiver.config.candidates()
	if err != nil {
		return receiverCandidates{}, err
	}
	var added []string
	for _, endpoint := range after.endpoints {
		if !slices.Contains(before.endpoints, endpoint) {
			added = append(added, endpoint)
		}
	}
	recovery := receiver.config.recovery
	recovery.mu.Lock()
	defer recovery.mu.Unlock()
	receiver.mu.Lock()
	defer receiver.mu.Unlock()
	receiver.candidates = after
	receiver.startCandidatesLocked(added)
	return after, nil
}

// Park only retries, preserving initial races and every admitted lane. Network
// queue pressure wakes fallback while another lane remains usable; once no
// usable lane remains, this generation cannot admit a replacement and exits for
// session-level recovery.
func (receiver *Receiver) waitForDemand(ctx context.Context) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		runtime := receiver.current()
		if runtimeEnding(runtime) {
			return session.ErrRuntimeClosed
		}
		if runtime.LaneSet().SchedulingDemand().NetworkWaitingBytes > 0 {
			return nil
		}
		if err := receiver.config.Clock.Wait(ctx, receiverRetryDelay, nil); err != nil {
			return err
		}
	}
}
