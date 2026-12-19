package relayset

import (
	"context"
	"errors"
	"slices"
	"time"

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

// A nil Refresh means the link has unresolved hints but no directory capable
// of resolving them. They still prevent a share-wide conclusion.
type PendingDiscovery struct {
	Refresh    func(context.Context) error
	RetryAfter time.Duration
	Changed    <-chan struct{}
	Cause      error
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
	if pending != nil && pending.RetryAfter > 0 {
		snapshot.retryAt = config.Clock.Now().Add(pending.RetryAfter)
	}
	return snapshot, nil
}

func (c receiverCandidates) canRefresh() bool {
	return c.pending != nil && c.pending.Refresh != nil
}

// Other links can displace the last targeted directory result. Keep our
// own deadline until it elapses or a new network or snapshot invalidates it.
func (c receiverCandidates) nextWave(config ReceiverConfig) (receiverCandidates, error) {
	if !c.canRefresh() {
		return c, nil
	}
	if config.Clock.Now().Before(c.retryAt) {
		select {
		case <-c.pending.Changed:
		default:
			return c, nil
		}
	}
	return config.candidates()
}

func (receiver *Receiver) candidateSnapshot() receiverCandidates {
	receiver.mu.Lock()
	defer receiver.mu.Unlock()
	return receiver.candidates
}

func (receiver *Receiver) expandCandidates(before receiverCandidates) {
	defer receiver.workers.Done()
	// One refresh may serve many links and publish several snapshots. Keep
	// one slot in the race until this link is complete or the pass ends.
	ctx, cancel := context.WithCancel(receiver.ctx)
	defer cancel()
	done := make(chan error, 1)
	refresh := before.pending.Refresh
	receiver.workers.Go(func() { done <- refresh(ctx) })

	for {
		var refreshErr error
		var finished bool
		select {
		case refreshErr = <-done:
			finished = true
		case <-before.pending.Changed:
		case <-ctx.Done():
			receiver.finishInitial("", ctx.Err())
			return
		}
		after, err := receiver.config.candidates()
		if err != nil {
			receiver.finishInitial("", errors.Join(refreshErr, err))
			return
		}
		receiver.admitNewCandidates(before, after)
		if after.pending == nil {
			receiver.finishInitial("", nil)
			return
		}
		if finished {
			if refreshErr == nil {
				refreshErr = after.pending.Cause
			}
			receiver.finishInitial("", refreshErr)
			return
		}
		before = after
	}
}

func (receiver *Receiver) admitNewCandidates(before, after receiverCandidates) {
	receiver.mu.Lock()
	defer receiver.mu.Unlock()
	receiver.candidates = after
	// Every previously known route already has a worker or a rejection for
	// this wave. Only the newly bound endpoints need admission.
	for _, endpoint := range after.endpoints {
		if slices.Contains(before.endpoints, endpoint) {
			continue
		}
		receiver.remaining++
		receiver.workers.Add(1)
		go receiver.run(endpoint)
	}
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
