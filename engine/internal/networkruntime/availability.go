package networkruntime

import (
	"errors"

	"github.com/windshare/windshare/connectivity/proxyroute"
	"github.com/windshare/windshare/engine/networkdirectory"
)

var (
	ErrUnavailable = networkdirectory.ErrUnavailable
	// A usable directory can lag behind a newly published share.
	ErrAliasUnresolved = errors.New("relay alias unresolved")
)

const (
	NoRelayCandidates networkdirectory.BlockingReason = "no_relay_candidates"
	ProxyAuth         networkdirectory.BlockingReason = networkdirectory.BlockingReason(proxyroute.Authentication)
	ProxyCertificate  networkdirectory.BlockingReason = networkdirectory.BlockingReason(proxyroute.Certificate)
	ProxyConfig       networkdirectory.BlockingReason = networkdirectory.BlockingReason(proxyroute.Configuration)
	ProxyUnavailable  networkdirectory.BlockingReason = "proxy_unavailable"
)

func ProxyReason(problem proxyroute.Problem) networkdirectory.BlockingReason {
	switch problem {
	case proxyroute.Authentication, proxyroute.Certificate, proxyroute.Configuration:
		return networkdirectory.BlockingReason(problem)
	default:
		return ProxyUnavailable
	}
}

// The directory also reports snapshot expiry. Only its independent mirror
// attempts can implicate the proxy, and trust errors must retain precedence.
func directoryProxy(blocked *networkdirectory.UnavailableError) *proxyroute.Failure {
	if blocked == nil || blocked.Reason != networkdirectory.SnapshotUnavailable {
		return nil
	}
	attempts, _ := errors.AsType[networkdirectory.MirrorFailures](blocked.Cause)
	return proxyroute.SharedFailure(attempts)
}

func directoryBlock(blocked *networkdirectory.UnavailableError) *networkdirectory.UnavailableError {
	if proxy := directoryProxy(blocked); proxy != nil {
		return &networkdirectory.UnavailableError{Reason: ProxyReason(proxy.Problem), Cause: proxy, RetryAt: blocked.RetryAt}
	}
	return blocked
}

// A missing official source cannot explain why all independent community
// seeds failed. Preserve distinct directory failures (especially trust errors).
func proxyBlock(failure *proxyroute.Failure, directoryErr error) *networkdirectory.UnavailableError {
	blocked, _ := errors.AsType[*networkdirectory.UnavailableError](directoryErr)
	if directoryErr != nil && blocked == nil {
		return nil
	}
	if blocked != nil && blocked.Reason != networkdirectory.Unprovisioned {
		if other := directoryProxy(blocked); other == nil || other.Problem != failure.Problem {
			return nil
		}
	}
	result := unavailable(failure, ProxyReason(failure.Problem))
	if blocked != nil {
		result.RetryAt = blocked.RetryAt
	}
	return result
}

// Unavailability reads the current default-network decision without fetching.
// Applications can reject a retry during cooldown without claiming admission
// started; all timing and coalescing still belong to the directory.
func (r *Runtime) Unavailability() *networkdirectory.UnavailableError {
	if r.community != nil {
		if plan, err := r.defaultPlan(); err == nil && len(plan.Network) > 0 {
			return nil
		}
	}
	if r.directory == nil {
		return unavailable(r.directoryError, networkdirectory.Unprovisioned)
	}
	if failure := r.directory.Unavailability(); failure != nil {
		if r.community == nil {
			return directoryBlock(failure)
		}
		return failure
	}
	plan, err := r.defaultPlan()
	if err != nil || len(plan.Network) == 0 {
		failure := unavailable(err, NoRelayCandidates)
		failure.RetryAt = r.directory.RetryAt()
		return failure
	}
	return nil
}

func unavailable(cause error, reason networkdirectory.BlockingReason) *networkdirectory.UnavailableError {
	if failure, ok := errors.AsType[*networkdirectory.UnavailableError](cause); ok {
		return failure
	}
	return &networkdirectory.UnavailableError{Reason: reason, Cause: cause}
}

func (r *Runtime) noCandidates() error {
	if failure := r.Unavailability(); failure != nil {
		return failure
	}
	failure := unavailable(nil, NoRelayCandidates)
	if r.directory != nil {
		failure.RetryAt = r.directory.RetryAt()
	}
	return failure
}
