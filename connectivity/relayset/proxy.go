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
	problem := proxyProblem(err)
	if generation == 0 && problem.waitingForRepair() {
		return stopProxyRoute
	}
	return problem
}

// A rejected first dial ends this attempt. Whether it also rules out
// failover depends on the proxy problem, independently of admission history.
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
		if route.stop != nil {
			continue
		}
		problem := route.backoff.cause
		if route.refusal != nil {
			if !route.standby() {
				continue
			}
			problem = route.refusal
		}
		wait := proxyProblem(problem)
		if !wait.waitingForRepair() || cause != nil && wait != shared {
			return nil
		}
		shared, cause = wait, problem
	}
	return cause
}
