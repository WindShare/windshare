package relaysetup

import (
	"context"
	"errors"
	"net/http"
	"time"
)

const installationRecoveryWindow = 30 * time.Second

// A new polling phase or manual resume starts with a clean window. Only a
// response from the pairing protocol can end a continuous outage. A different
// route or a different kind of network error still belongs to the same outage.
type pollOutage struct {
	since    time.Time
	failure  error
	reported bool
}

func (outage *pollOutage) observe(started, now time.Time, failure error, stage string, delay time.Duration) PollingChange {
	if stage != codeTemporarilyUnavailable {
		reported := outage.reported
		*outage = pollOutage{}
		if reported {
			return PollRecovered
		}
		return ""
	}
	if outage.failure == nil {
		outage.since = started
	}
	outage.failure = failure
	// Hide a single brief interruption, but give feedback before a long backoff.
	if !outage.reported && (now.Sub(outage.since) >= defaultRetryDelay || delay > defaultRetryDelay) {
		outage.reported = true
		return PollRetrying
	}
	return ""
}

// Approval expires on the server's clock. A lost installation acknowledgment
// may still be recoverable after that expiry, so only the outage limits it.
func (outage pollOutage) deadline(phase setupPhase, started time.Time) time.Time {
	if approval, ok := phase.(awaiting); ok {
		return time.UnixMilli(approval.Enrollment.ExpiresAt)
	}
	if outage.failure != nil {
		return outage.since.Add(installationRecoveryWindow)
	}
	return started.Add(installationRecoveryWindow)
}

func (run *workflow) poll(ctx context.Context, pending *PendingSetup, progress func(Progress), attempt func(context.Context) error) error {
	var interval time.Duration
	if approval, ok := pending.phase.(awaiting); ok {
		interval = time.Duration(approval.Enrollment.IntervalMS) * time.Millisecond
	}
	var outage pollOutage
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		started := run.dependencies.Now()
		deadline := outage.deadline(pending.phase, started)
		if !started.Before(deadline) {
			return run.endPolling(pending, outage)
		}
		// Bound the in-flight request as well as the backoff. The parent must
		// remain usable for the checkpoint or expiry cleanup after polling.
		request, cancel := context.WithTimeout(ctx, deadline.Sub(started))
		err := attempt(request)
		timedOut := request.Err() == context.DeadlineExceeded
		cancel()
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if timedOut {
			return run.endPolling(pending, outage)
		}
		stage, delay, retry := transientFailure(err)
		if !retry {
			return err
		}
		now := run.dependencies.Now()
		delay = max(delay, interval)
		change := outage.observe(started, now, err, stage, delay)
		if _, waiting := pending.phase.(awaiting); waiting || outage.failure != nil {
			if !now.Before(deadline) {
				return run.endPolling(pending, outage)
			}
			delay = min(delay, deadline.Sub(now))
		} else if delay > installationRecoveryWindow {
			// A healthy but rate-limited console may ask for a longer wait
			// than we can offer interactively. Let the caller resume later.
			return err
		}
		run.emit(progress, Progress{Stage: stage, OperationID: pending.OperationID,
			EnrollmentID: pending.enrollment().ID, RetryAfter: delay, PollingChange: change})
		if err := run.dependencies.Wait(ctx, delay); err != nil {
			return err
		}
	}
}

func (run *workflow) endPolling(pending *PendingSetup, outage pollOutage) error {
	if _, waiting := pending.phase.(awaiting); waiting {
		return ErrExpired
	}
	err := outage.failure
	if err == nil {
		err = &transportError{method: http.MethodPost, cause: context.DeadlineExceeded}
	}
	logFailure(run.dependencies.Log, "relay_installation_recovery_exhausted", err,
		"operation_id", pending.OperationID, "enrollment_id", pending.enrollment().ID,
		"window", installationRecoveryWindow, "problem", ConnectionProblemOf(err))
	return err
}

// Windows (WSAHOST_NOT_FOUND) and macOS (EAI_NONAME) report offline or
// roaming DNS failures as net.DNSError{IsNotFound: true}. Initial discovery
// and enrollment creation do not poll, so polling relies on phase deadlines
// rather than treating IsNotFound as permanent.
func retryableConnectionFailure(cause error) bool {
	return !isTLSCertificateError(cause) && !isTLSHandshakeError(cause) &&
		!errors.Is(cause, http.ErrSchemeMismatch)
}

func retryableProxyFailure(failure *proxyFailure) bool {
	if failure.problem != problemProxy {
		return false
	}
	switch failure.status {
	case 0:
		return retryableConnectionFailure(failure.cause)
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
	if transport, ok := errors.AsType[*transportError](err); ok {
		if !retryableConnectionFailure(transport.cause) {
			return "", 0, false
		}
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
