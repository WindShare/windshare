package receiversession

import (
	"context"
	"sync"

	"github.com/windshare/windshare/core/content"
	"github.com/windshare/windshare/core/session/revisionaccess"
	"github.com/windshare/windshare/core/transfer/revisionwait"
)

// A single interactive retry can claim the next opportunity on this generation.
// Its bounded context covers the retry OPEN, never the subsequent read or release.
type revisionRetry struct {
	deferral revisionwait.DownloadDeferred
	release  chan revisionwait.ReleaseOutcome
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

// A handle can still enter cleanup even if nothing is currently releasing.
func (client *receiverRevisionClient) canObserveRelease() bool {
	return len(client.leases) > 0 || client.overlaps > 0 || client.releasing > 0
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
	case !client.canObserveRelease():
		client.retry.release <- revisionwait.ReleaseUnconfirmed
	default:
		return
	}
	client.retry.release = nil
}

// Only a bounded request with a denial from this generation may defer
// subsequent downloads. An idle release pipeline says nothing about who
// should get the next OPEN.
func (runtime *Runtime) PrioritizeRevisionRetry(ctx context.Context, signal *revisionwait.CapacitySignal) *revisionwait.RetryTurn {
	if _, bounded := ctx.Deadline(); !bounded || ctx.Err() != nil || signal == nil ||
		signal.ProtocolSession().IsZero() || signal.ProtocolSession() != runtime.ProtocolSessionID() {
		return nil
	}
	client := runtime.revisions
	client.mu.Lock()
	defer client.mu.Unlock()
	if client.closed || runtime.Lifetime().Err() != nil || client.activeRetry() != nil {
		return nil
	}
	retry := &revisionRetry{deferral: revisionwait.DownloadDeferred{
		Signal: signal, TurnDone: ctx.Done(), SessionDone: runtime.Lifetime().Done(),
	}}
	client.retry = retry
	return &revisionwait.RetryTurn{WatchRelease: sync.OnceValue(func() <-chan revisionwait.ReleaseOutcome {
		client.mu.Lock()
		defer client.mu.Unlock()
		// A live handle may enter inline or background cleanup during the
		// probe. Without any such candidate, never wait out an idle budget.
		if client.activeRetry() != retry || !client.canObserveRelease() {
			return nil
		}
		retry.release = make(chan revisionwait.ReleaseOutcome, 1)
		return retry.release
	})}
}

// Registration and the opening count share one linearization point. Never
// wait under the mutex or keep a protocol operation alive while yielding.
func (client *receiverRevisionClient) beginOpen(intent revisionaccess.OpenIntent) error {
	client.mu.Lock()
	defer client.mu.Unlock()
	if intent == revisionaccess.OpenDownload {
		if retry := client.activeRetry(); retry != nil {
			return &retry.deferral
		}
	}
	client.opening++
	return nil
}

// Called with client.mu held. Expiry also works if the caller is stuck in OPEN.
func (client *receiverRevisionClient) activeRetry() *revisionRetry {
	if client.retry != nil {
		select {
		case <-client.retry.deferral.TurnDone:
			client.retry = nil
		case <-client.retry.deferral.SessionDone:
			client.retry = nil
		default:
		}
	}
	return client.retry
}
