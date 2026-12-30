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

// A sender can wait for a proxy repair after registration. Receiver failover
// instead depends on the lifetime of the whole receive operation.
func proxyRecovery(err error, generation uint64) proxyDisposition {
	problem := proxyProblem(err)
	if generation == 0 && problem.waitingForRepair() {
		return stopProxyRoute
	}
	return problem
}

// Proxy failures have the same meaning before and after admission.
func proxyProblem(err error) proxyDisposition {
	failure := proxyroute.OnlyFailure(err)
	if failure == nil {
		return normalRecovery
	}
	if !failure.RequiresAction() {
		return retryProxyConnection
	}
	switch failure.Problem {
	case proxyroute.Authentication:
		return awaitProxyAuthentication
	case proxyroute.Certificate:
		return awaitProxyCertificate
	}
	return stopProxyRoute
}

func (p proxyDisposition) waitingForRepair() bool {
	return p == awaitProxyAuthentication || p == awaitProxyCertificate
}

func (p proxyDisposition) registrationWait(fallback RegistrationState) RegistrationState {
	switch p {
	case awaitProxyAuthentication:
		return RegistrationProxyAuth
	case awaitProxyCertificate:
		return RegistrationProxyCertificate
	default:
		return fallback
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
		if route.stop != nil || route.refusal != nil {
			continue
		}
		problem := route.backoff.cause
		wait := proxyProblem(problem)
		if !wait.waitingForRepair() || cause != nil && wait != shared {
			return nil
		}
		shared, cause = wait, problem
	}
	return cause
}
