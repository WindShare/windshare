package engine

import (
	"errors"

	"github.com/windshare/windshare/connectivity/proxyroute"
	"github.com/windshare/windshare/engine/internal/networkruntime"
	"github.com/windshare/windshare/engine/networkdirectory"
)

func classifyNetworkBlock(cause error) (Failure, bool) {
	blocked, _ := errors.AsType[*NetworkUnavailableError](cause)
	if blocked != nil {
		switch blocked.Reason {
		case NetworkProxyAuth, NetworkProxyCertificate, NetworkProxyConfig, NetworkProxyUnavailable:
			// A standalone decision can be projected without its diagnostic cause.
			// Joined routes still need agreement across all independent failures.
			type multiError interface {
				error
				Unwrap() []error
			}
			if _, joined := errors.AsType[multiError](cause); !joined {
				return Failure{Code: FailureCode(blocked.Reason)}, true
			}
		default:
			return Failure{Code: FailureNetworkUnavailable}, true
		}
	}
	if proxy := proxyroute.OnlyFailure(cause); proxy != nil {
		return Failure{Code: FailureCode(networkruntime.ProxyReason(proxy.Problem))}, true
	}
	if blocked != nil {
		return Failure{Code: FailureNetworkUnavailable}, true
	}
	return Failure{}, false
}

var ErrNetworkUnavailable = networkdirectory.ErrUnavailable

type NetworkUnavailableError = networkdirectory.UnavailableError
type NetworkBlockingReason = networkdirectory.BlockingReason

const (
	NetworkUnprovisioned        = networkdirectory.Unprovisioned
	NetworkInvalidConfiguration = networkdirectory.InvalidConfiguration
	NetworkTrustStateUnreadable = networkdirectory.TrustStateUnreadable
	NetworkTrustStateInvalid    = networkdirectory.TrustStateInvalid
	NetworkTrustStateUnwritable = networkdirectory.TrustStateUnwritable
	NetworkDirectoryUnavailable = networkdirectory.SnapshotUnavailable
	NetworkNoRelayCandidates    = networkruntime.NoRelayCandidates
	NetworkProxyAuth            = networkruntime.ProxyAuth
	NetworkProxyCertificate     = networkruntime.ProxyCertificate
	NetworkProxyConfig          = networkruntime.ProxyConfig
	NetworkProxyUnavailable     = networkruntime.ProxyUnavailable
)

// NetworkUnavailability reports the default network's current blocking reason
// and permitted retry time. It neither starts maintenance nor judges explicit
// relays, which remain independent of the built-in network.
func (engine *Engine) NetworkUnavailability() *NetworkUnavailableError {
	return engine.network.Unavailability()
}
