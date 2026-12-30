package community

import (
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/publicsuffix"
)

const (
	// Delegated routes have no independent evidence of network diversity.
	maxDelegatedPeers = maximumPeers / 4
	maxPeersPerSite   = 2
	maxPeersPerIP     = 2
	maxPeersPerPrefix = 4
)

func quotaSite(host string) string {
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	if ip, err := netip.ParseAddr(host); err == nil {
		return ip.Unmap().String()
	}
	site, err := publicsuffix.EffectiveTLDPlusOne(host)
	if err != nil {
		return host
	}
	return site
}

func (p peer) failureDomain(scope Scope, now time.Time) string {
	if p.host.generation != scope.Generation || !p.host.until.After(now) {
		return ""
	}
	if p.host.publicIP.IsValid() {
		return publicPrefix(p.host.publicIP).String()
	}
	return p.host.delegatedSite
}

type quotaKey struct {
	generation uint64
	identity   string
	site       string
	ip         netip.Addr
}

func (p peer) quotaKey() quotaKey {
	return p.host.quotaKey(p.d.RelayEndpoint)
}

func (h hostObservation) quotaKey(identity string) quotaKey {
	return quotaKey{generation: h.generation, identity: identity, site: h.delegatedSite, ip: h.publicIP}
}

// Quotas count distinct endpoints, not the number of shares or Origins using
// each endpoint. Cache protection, STUN and live registrations have different
// lifetimes, so each applies the same limits to its own set.
type sourceSet map[quotaKey]int

func (s sourceSet) add(key quotaKey) bool {
	if s[key] == 0 && !s.allows(key) {
		return false
	}
	s[key]++
	return true
}

func (s sourceSet) allows(key quotaKey) bool {
	var delegated, sameSite, sameIP, samePrefix int
	for other := range s {
		if other.generation != key.generation {
			continue
		}
		if other.site != "" {
			delegated++
			if other.site == key.site {
				sameSite++
			}
		} else if key.ip.IsValid() {
			if other.ip == key.ip {
				sameIP++
			}
			if publicPrefix(key.ip).Contains(other.ip) {
				samePrefix++
			}
		}
	}
	if key.site != "" {
		return delegated < maxDelegatedPeers && sameSite < maxPeersPerSite
	}
	return key.ip.IsValid() && sameIP < maxPeersPerIP && samePrefix < maxPeersPerPrefix
}

type registrationBudget struct {
	mu      sync.Mutex
	active  sourceSet
	changed chan struct{}
}

func (b *registrationBudget) tryReserve(key quotaKey) (func(), <-chan struct{}) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.active == nil {
		b.active = make(sourceSet)
	}
	if !b.active.add(key) {
		if b.changed == nil {
			b.changed = make(chan struct{})
		}
		return nil, b.changed
	}
	return func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		b.active[key]--
		if b.active[key] == 0 {
			delete(b.active, key)
			if b.changed != nil {
				close(b.changed)
				b.changed = nil
			}
		}
	}, nil
}

// A proof outside the source budget may be used as a standby, but cannot
// pin cache space against other discoveries. Prefer longer-lived evidence.
func evictionCandidate(peers map[string]peer, now time.Time) string {
	ids := make([]string, 0, len(peers))
	for id, entry := range peers {
		if int64(entry.d.ExpiresAt) <= now.Unix() {
			return id
		}
		ids = append(ids, id)
	}
	slices.SortFunc(ids, func(a, b string) int {
		if n := peers[b].host.until.Compare(peers[a].host.until); n != 0 {
			return n
		}
		return strings.Compare(a, b)
	})
	protected := make(sourceSet)
	var oldest string
	for _, id := range ids {
		entry := peers[id]
		useful := entry.host.until.After(now) && (entry.hasVerifiedOrigin(now) || len(entry.host.stun) > 0)
		if useful && protected.add(entry.quotaKey()) {
			continue
		}
		if oldest == "" || entry.d.ExpiresAt < peers[oldest].d.ExpiresAt {
			oldest = id
		}
	}
	return oldest
}
