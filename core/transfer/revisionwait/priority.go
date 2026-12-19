package revisionwait

import "context"

// RetryTurn gives a single interactive request precedence over new download
// opens until its bounded context ends. Arm the watch immediately before the
// first retry so earlier confirmations cannot justify another probe.
type RetryTurn struct {
	// A nil channel means there is no local release to observe. The turn
	// still protects the first retry through the sender's backoff.
	WatchRelease func() <-chan ReleaseOutcome
}

// DownloadDeferred is local admission pressure. No OPEN was sent, so neither
// the sender's retry budget nor the release pipeline should be charged.
type DownloadDeferred struct {
	Signal      *CapacitySignal
	TurnDone    <-chan struct{}
	SessionDone <-chan struct{}
}

func (*DownloadDeferred) Error() string { return "download deferred for interactive retry" }

func MatchDownloadDeferred(err error) (*DownloadDeferred, bool) {
	d, ok := err.(*DownloadDeferred) //nolint:errorlint // Wrapped failures cannot authorize a scheduling decision.
	return d, ok && d != nil && d.Signal.valid() && d.TurnDone != nil && d.SessionDone != nil
}

func (d *DownloadDeferred) Wait(ctx context.Context) error {
	select {
	case <-d.TurnDone:
	case <-d.SessionDone:
		// The next admission resolves the current protocol generation again.
	case <-ctx.Done():
	}
	return ctx.Err()
}
