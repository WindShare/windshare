package relaysetup

import (
	"context"
	"errors"
	"net/http"
	"time"
)

const (
	installationRecoveryWindow = 30 * time.Second
	// maximumApprovalRetryDelay caps one approval-polling sleep so a malformed or
	// excessive remote retry_after_ms cannot stall polling until ExpiresAt, while
	// still honoring standard 1-minute server rate-limit windows.
	maximumApprovalRetryDelay = time.Minute
)

// A new polling phase or manual resume starts with a clean outage indicator.
// pollOutage tracks continuous availability outages for UI feedback and for
// preserving the original outage cause if a follow-up attempt stalls into the
// phase deadline. Phase lifetimes themselves are bounded separately so
// rate-limit responses cannot extend installation indefinitely.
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
// may still be recoverable after that expiry, so only the interactive recovery
// window limits installation polling.
func pollDeadline(phase setupPhase, phaseStart time.Time) time.Time {
	if approval, ok := phase.(awaiting); ok {
		return time.UnixMilli(approval.Enrollment.ExpiresAt)
	}
	return phaseStart.Add(installationRecoveryWindow)
}

func (run *workflow) poll(ctx context.Context, pending *PendingSetup, progress func(Progress), attempt func(context.Context) error) error {
	var (
		deadline    time.Time
		hasDeadline bool
		interval    time.Duration
	)
	approval, waiting := pending.phase.(awaiting)
	if waiting {
		interval = time.Duration(approval.Enrollment.IntervalMS) * time.Millisecond
	}
	var outage pollOutage
	var notices approvalNotices
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		started := run.dependencies.Now()
		if !hasDeadline {
			deadline = pollDeadline(pending.phase, started)
			hasDeadline = true
		}
		if !started.Before(deadline) {
			return run.endPolling(pending, outage.failure)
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
			return run.endPolling(pending, outage.failure)
		}
		stage, delay, retry := transientFailure(pending.phase, err)
		if !retry {
			return err
		}
		now := run.dependencies.Now()
		delay = max(delay, interval)
		remaining := deadline.Sub(now)
		if waiting {
			if remaining <= 0 {
				return run.endPolling(pending, outage.failure)
			}
			if delay > maximumApprovalRetryDelay && remaining > maximumApprovalRetryDelay {
				run.dependencies.Log.Info("relay_approval_retry_clamped",
					"operation_id", pending.OperationID,
					"enrollment_id", pending.enrollment().ID,
					"stage", stage,
					"requested_retry_after", delay,
					"clamped_retry_after", maximumApprovalRetryDelay,
					"remaining", remaining)
				delay = maximumApprovalRetryDelay
			}
			delay = min(delay, remaining)
		} else if delay >= remaining {
			// Another installation retry cannot start before the interactive
			// window ends; surface the real failure immediately and keep the
			// checkpoint resumable instead of sleeping without retrying.
			return run.endPolling(pending, err, "retry_after", delay, "remaining", max(remaining, 0))
		}
		run.emit(progress, Progress{
			Stage: stage, OperationID: pending.OperationID, EnrollmentID: pending.enrollment().ID,
			RetryAfter: delay, PollingChange: outage.observe(started, now, err, stage, delay),
			ApprovalLimitNotice: notices.observe(err),
		})
		if err := run.dependencies.Wait(ctx, delay); err != nil {
			return err
		}
	}
}

// The relay repeats its last decision for resumed claimants. Only a change
// needs a new notice, even across an intervening transport outage.
type approvalNotices struct {
	last ApprovalLimit
}

func (notices *approvalNotices) observe(err error) ApprovalLimit {
	failure, ok := errors.AsType[*apiFailure](err)
	if !ok || failure.ErrorCode != codeAuthorizationPending || failure.LastApprovalLimit == notices.last {
		return ""
	}
	switch failure.LastApprovalLimit {
	case ApprovalAccountFull, ApprovalNodeFull:
		notices.last = failure.LastApprovalLimit
		return notices.last
	default:
		return ""
	}
}

func (run *workflow) endPolling(pending *PendingSetup, failure error, attrs ...any) error {
	if _, waiting := pending.phase.(awaiting); waiting {
		return ErrExpired
	}
	if failure == nil {
		failure = &transportError{method: http.MethodPost, cause: context.DeadlineExceeded}
	}
	base := [...]any{
		"operation_id", pending.OperationID,
		"enrollment_id", pending.enrollment().ID,
		"window", installationRecoveryWindow,
		"problem", ConnectionProblemOf(failure),
	}
	fields := make([]any, 0, len(base)+len(attrs))
	fields = append(fields, base[:]...)
	fields = append(fields, attrs...)
	logFailure(run.dependencies.Log, "relay_installation_recovery_exhausted", failure, fields...)
	return failure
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

// transientFailure classifies failures that a polling phase should back off
// and retry, mapping transport outages and 5xx responses onto the same progress
// stage while preserving distinct error types for callers and logs.
func transientFailure(phase setupPhase, err error) (stage string, delay time.Duration, ok bool) {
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
	if failure, ok := errors.AsType[*apiFailure](err); ok && failure.retryableDuring(phase) {
		return failure.ErrorCode, failure.delay(), true
	}
	return "", 0, false
}
