package receiversession

import (
	"context"

	"github.com/windshare/windshare/core/content"
	"github.com/windshare/windshare/core/session/protocolsession"
	"github.com/windshare/windshare/core/transfer/revisionwait"
)

// A single interactive retry can claim the next opportunity on this generation.
// Its bounded context covers the retry OPEN, never the subsequent read or release.
type revisionRetry struct {
	done    <-chan struct{}
	release chan revisionwait.ReleaseOutcome
}

// Overlap permits cover the interval before a worker even starts its RELEASE.
// Inline releases use no permits. Neither counter measures free sender capacity.
func (client *receiverRevisionClient) tryReserveReleaseOverlap() func() {
	const limit = int(min(content.DefaultSessionActiveLeases, content.DefaultSessionStableHandles))
	client.mu.Lock()
	defer client.mu.Unlock()
	// Each permit can lead to another OPEN. Reserve no capacity for hypothetical
	// previews. Smaller senders and unconfirmed releases still require backoff.
	committed := len(client.leases) + client.opening + client.releasing + client.overlaps
	if client.closed || client.overlaps >= revisionwait.MaxBackgroundReleases || committed >= limit {
		return nil
	}
	client.overlaps++
	return func() {
		client.mu.Lock()
		client.overlaps--
		client.notifyRelease(false)
		client.mu.Unlock()
	}
}

// Called with client.mu held. Only an authenticated RELEASE response proves
// progress. Losing the last possible confirmation permits a backoff-only retry.
func (client *receiverRevisionClient) notifyRelease(confirmed bool) {
	if client.retry == nil || client.retry.release == nil {
		return
	}
	switch {
	case confirmed:
		client.retry.release <- revisionwait.ReleaseConfirmed
	case client.overlaps == 0 && client.releasing == 0:
		client.retry.release <- revisionwait.ReleaseUnconfirmed
	default:
		return
	}
	client.retry.release = nil
}

// PrioritizeRevisionRetry registers one bounded opportunity after a verified
// denial. Without a deadline, a stalled caller could block every later OPEN.
func (runtime *Runtime) PrioritizeRevisionRetry(ctx context.Context, owner protocolsession.ProtocolSessionID) <-chan revisionwait.ReleaseOutcome {
	if _, bounded := ctx.Deadline(); !bounded || owner.IsZero() || owner != runtime.ProtocolSessionID() || ctx.Err() != nil {
		return nil
	}
	client := runtime.revisions
	client.mu.Lock()
	defer client.mu.Unlock()
	if client.closed || client.activeRetry() != nil || (client.overlaps == 0 && client.releasing == 0) {
		return nil
	}
	client.retry = &revisionRetry{done: ctx.Done(), release: make(chan revisionwait.ReleaseOutcome, 1)}
	return client.retry.release
}

// Access under client.mu keeps registration atomic with the last release.
// Keep only the cancellation channel, never a caller's context or payload.
func (client *receiverRevisionClient) activeRetry() <-chan struct{} {
	if client.retry != nil {
		select {
		case <-client.retry.done:
			client.retry = nil
		default:
			return client.retry.done
		}
	}
	return nil
}

func (runtime *Runtime) WaitForDownloadOpen(ctx context.Context) error {
	client := runtime.revisions
	client.mu.Lock()
	done := client.activeRetry()
	client.mu.Unlock()
	if done == nil {
		return nil
	}
	select {
	case <-done:
	case <-ctx.Done():
	case <-runtime.Lifetime().Done():
		// Let the continuation choose the replacement runtime on OPEN.
	}
	return ctx.Err()
}
