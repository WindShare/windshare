package relaysetup

import (
	"context"
	"errors"
	"net"
	"net/http"
	"time"
)

// Two short waits let a local proxy restart without leaving installation
// blocked indefinitely when the proxy cannot reach the console.
const maximumProxyRetries = 2

// Each polling phase and explicit resume gets a fresh retry budget. Approval
// responses reset it, so a long wait for the owner never spends that budget.
func (run *workflow) pollingRetry(ctx context.Context, pending *PendingSetup, progress func(Progress), interval time.Duration) func(error) error {
	consecutiveProxyFailures := 0
	return func(err error) error {
		stage, delay, ok := transientFailure(err)
		if !ok {
			return err
		}
		if failure, proxy := errors.AsType[*proxyFailure](err); proxy {
			consecutiveProxyFailures++
			if consecutiveProxyFailures > maximumProxyRetries {
				run.dependencies.Log.Info("relay_proxy_retries_exhausted",
					"operation_id", pending.OperationID, "phase", pending.phase.stage(),
					"attempts", consecutiveProxyFailures, failure.diagnostic())
				return err
			}
		} else {
			consecutiveProxyFailures = 0
		}
		delay = max(delay, interval)
		run.emit(progress, Progress{Stage: stage, OperationID: pending.OperationID, EnrollmentID: pending.enrollment().ID, RetryAfter: delay})
		return run.dependencies.Wait(ctx, delay)
	}
}

func retryableProxyFailure(failure *proxyFailure) bool {
	if failure.problem != problemProxy {
		return false
	}
	switch failure.status {
	case 0:
		dns, ok := errors.AsType[*net.DNSError](failure.cause)
		return !isTLSCertificateError(failure.cause) && (!ok || !dns.IsNotFound)
	case http.StatusRequestTimeout, http.StatusTooManyRequests:
		return true
	case http.StatusNotImplemented, http.StatusHTTPVersionNotSupported, http.StatusNetworkAuthenticationRequired:
		return false
	default:
		return failure.status >= http.StatusInternalServerError
	}
}

// transientFailure classifies failures that polling loops should back off and
// retry, mapping transport outages and 5xx responses onto the same progress
// stage while preserving distinct error types for callers and logs.
func transientFailure(err error) (stage string, delay time.Duration, ok bool) {
	if proxy, ok := errors.AsType[*proxyFailure](err); ok {
		if !retryableProxyFailure(proxy) {
			return "", 0, false
		}
		return codeTemporarilyUnavailable, defaultRetryDelay, true
	}
	if _, ok := errors.AsType[*transportError](err); ok {
		return codeTemporarilyUnavailable, defaultRetryDelay, true
	}
	if statusErr, ok := errors.AsType[*serverStatusError](err); ok {
		return codeTemporarilyUnavailable, statusErr.delay(), true
	}
	if failure, ok := errors.AsType[*apiFailure](err); ok && failure.temporary() {
		return failure.ErrorCode, failure.delay(), true
	}
	return "", 0, false
}
