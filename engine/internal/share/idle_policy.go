package share

import (
	"errors"
	"slices"
	"time"

	"github.com/windshare/windshare/connectivity/relayplan"
	"github.com/windshare/windshare/core/serviceauthority"
)

const (
	anonymousTimeout         = 2 * time.Hour
	publicTimeout            = 6 * time.Hour
	extendedTimeout          = 24 * time.Hour
	MaximumPublicTimeout     = 72 * time.Hour
	desktopConfiguredTimeout = 96 * time.Hour
)

var ErrIdleTimeout = errors.New("invalid share idle timeout")

// The zero value leaves configured-only shares running indefinitely. An
// override is a request, bounded by the identity actually used to publish.
type IdlePolicy struct {
	configured time.Duration
	requested  time.Duration
}

func DesktopIdlePolicy() IdlePolicy {
	return IdlePolicy{configured: desktopConfiguredTimeout}
}

func RequestedIdlePolicy(timeout time.Duration, public bool) (IdlePolicy, error) {
	if timeout < 0 || (public && (timeout == 0 || timeout > MaximumPublicTimeout)) {
		return IdlePolicy{}, ErrIdleTimeout
	}
	return IdlePolicy{configured: timeout, requested: timeout}, nil
}

type IdleStatus struct {
	Timeout   time.Duration
	CanExtend bool
}

type attributionReader func() (serviceauthority.ShareAttribution, <-chan struct{})

func (p IdlePolicy) freeze(network []relayplan.Candidate, frozen []string, read attributionReader) (IdleStatus, <-chan struct{}) {
	public := false
	for _, route := range network {
		if !slices.Contains(frozen, route.URL) {
			continue
		}
		public = true
		if route.Source == relayplan.Official && read != nil {
			identity, changed := read()
			return p.publicStatus(identity), changed
		}
	}
	if public {
		return IdleStatus{Timeout: p.boundedTimeout(publicTimeout)}, nil
	}
	return IdleStatus{Timeout: p.configured}, nil
}

func (p IdlePolicy) publicStatus(identity serviceauthority.ShareAttribution) IdleStatus {
	limit := publicTimeout
	switch identity {
	case serviceauthority.ShareAttributionAnonymous:
		limit = anonymousTimeout
	case serviceauthority.ShareAttributionAccount:
		limit = MaximumPublicTimeout
	}
	timeout := p.boundedTimeout(limit)
	return IdleStatus{Timeout: timeout, CanExtend: identity == serviceauthority.ShareAttributionAccount && timeout < limit}
}

func (p IdlePolicy) boundedTimeout(limit time.Duration) time.Duration {
	if p.requested == 0 {
		return min(publicTimeout, limit)
	}
	return min(p.requested, limit)
}
