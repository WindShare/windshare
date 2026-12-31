package relayset

import "github.com/windshare/windshare/connectivity/proxyroute"

type proxyDisposition uint8

const (
	normalRecovery proxyDisposition = iota
	retryProxyConnection
	stopProxyRoute
	awaitProxyAuthentication
	awaitProxyCertificate
)

// The proxy can renew its certificate or restore credentials while a share is
// live. Keep admitted routes recoverable without holding up a new share or join.
func proxyRecovery(err error, generation uint64) proxyDisposition {
	failure := proxyroute.OnlyFailure(err)
	if failure == nil {
		return normalRecovery
	}
	if !failure.RequiresAction() {
		return retryProxyConnection
	}
	if generation > 0 {
		switch failure.Problem {
		case proxyroute.Authentication:
			return awaitProxyAuthentication
		case proxyroute.Certificate:
			return awaitProxyCertificate
		}
	}
	return stopProxyRoute
}

func (p proxyDisposition) waitingForRepair() bool {
	return p == awaitProxyAuthentication || p == awaitProxyCertificate
}

func (p proxyDisposition) problem() proxyroute.Problem {
	switch p {
	case retryProxyConnection:
		return proxyroute.Connection
	case awaitProxyAuthentication:
		return proxyroute.Authentication
	case awaitProxyCertificate:
		return proxyroute.Certificate
	default:
		return ""
	}
}

// ReconnectCause reports an actionable wait only when every remaining
// endpoint agrees. A dial in flight or a transient outage is inconclusive.
func (recovery *ReceiverRecovery) ReconnectCause() error {
	recovery.mu.Lock()
	defer recovery.mu.Unlock()
	var cause error
	var shared proxyDisposition
	for _, route := range recovery.routes {
		if route.disabled != nil || route.stop != nil {
			continue
		}
		wait := proxyRecovery(route.backoff.cause, route.generation)
		if !wait.waitingForRepair() || cause != nil && wait != shared {
			return nil
		}
		shared, cause = wait, route.backoff.cause
	}
	return cause
}
