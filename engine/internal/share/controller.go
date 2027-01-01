package share

import (
	"context"
	"slices"
	"sync"

	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/core/catalog"
)

// Controller retains the first service-ready result independently of diagnostic
// delivery and caller presentation. Closing readyDone publishes immutable state.
type Controller struct {
	activity         shareActivity
	mu               sync.Mutex
	relayStatus      func() relayset.SenderStatus
	finalRelayStatus relayset.SenderStatus
	hasRelayStatus   bool
	finished         bool
	omittedDirs      map[catalog.DirectoryID]struct{}
	omissions        SourceOmissionSummary
	ready            Ready
	readyErr         error
	readyDone        chan struct{}
	readyOnce        sync.Once
}

func NewController() *Controller {
	return &Controller{readyDone: make(chan struct{})}
}

func (c *Controller) Ready(ctx context.Context) (Ready, error) {
	select {
	case <-ctx.Done():
		return Ready{}, context.Cause(ctx)
	case <-c.readyDone:
		return cloneReady(c.ready), c.readyErr
	}
}

func cloneReady(ready Ready) Ready {
	// Ready remains queryable after publication. Neither the preparation
	// provider nor a consumer may mutate the retained capability authority.
	ready.Capability = ready.Capability.Clone()
	ready.FrozenCandidates = slices.Clone(ready.FrozenCandidates)
	ready.Registrations.Candidates = slices.Clone(ready.Registrations.Candidates)
	ready.Registrations.Admitted = slices.Clone(ready.Registrations.Admitted)
	ready.Registrations.Rejected = slices.Clone(ready.Registrations.Rejected)
	return ready
}

func (c *Controller) publish(ready Ready, routes RoutePublisher) bool {
	published := false
	c.readyOnce.Do(func() {
		published = true
		// Provider hints predate registration. Only clone them for a
		// standalone sender without a route selection policy.
		if routes != nil {
			ready.Capability.Relays, ready.Capability.NodeAliases = nil, nil
		}
		c.ready = cloneReady(ready)
		if routes != nil {
			// Take ownership once so later pickups and link queries see
			// identical routes even if discovery or verification changes.
			hints := routes.PublishRelayHints(ready.Registrations.Candidates)
			c.ready.Capability.Relays = hints.Relays
			c.ready.Capability.NodeAliases = hints.NodeAliases
			c.ready.FrozenCandidates = hints.Candidates
		}
		close(c.readyDone)
	})
	return published
}

// CancelBeforeReady arbitrates a replacement against the first publication.
// The old task can still be joined normally after its startup is withdrawn.
func (c *Controller) CancelBeforeReady(cancel func()) bool {
	cancelled := false
	c.readyOnce.Do(func() {
		cancelled = true
		cancel()
		c.readyErr = context.Canceled
		close(c.readyDone)
	})
	return cancelled
}

func (c *Controller) finish(err error) {
	c.mu.Lock()
	c.finished = true
	if c.relayStatus != nil {
		c.finalRelayStatus = c.relayStatus()
		c.relayStatus = nil
	}
	// Release the per-directory deduplication map once scans have joined;
	// terminal snapshots retain only the bounded aggregate count and samples.
	c.omittedDirs = nil
	c.mu.Unlock()
	c.readyOnce.Do(func() {
		c.readyErr = err
		close(c.readyDone)
	})
}
