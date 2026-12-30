package relayset

import "github.com/windshare/windshare/connectivity/proxyroute"

type proxyDisposition uint8

const (
	normalRecovery proxyDisposition = iota
	retryProxyConnection
	stopProxyRoute
	awaitProxyAuthentication
)

// Process settings are fixed, but authentication can be restored outside
// WindShare. Preserve a previously admitted route without making a new share
// or join wait for the user to repair credentials.
func proxyRecovery(err error, generation uint64) proxyDisposition {
	failure := proxyroute.OnlyFailure(err)
	if failure == nil {
		return normalRecovery
	}
	if !failure.RequiresAction() {
		return retryProxyConnection
	}
	if failure.Problem == proxyroute.Authentication && generation > 0 {
		return awaitProxyAuthentication
	}
	return stopProxyRoute
}

// ReconnectCause reports an actionable wait only when every remaining
// endpoint agrees. A dial in flight or a transient outage is inconclusive.
func (recovery *ReceiverRecovery) ReconnectCause() error {
	recovery.mu.Lock()
	defer recovery.mu.Unlock()
	var cause error
	for _, route := range recovery.routes {
		if route.disabled != nil || route.stop != nil {
			continue
		}
		if proxyRecovery(route.backoff.cause, route.generation) != awaitProxyAuthentication {
			return nil
		}
		cause = route.backoff.cause
	}
	return cause
}
