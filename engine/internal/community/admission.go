package community

import (
	"net/netip"
	"slices"
	"strings"
	"time"

	"golang.org/x/net/publicsuffix"
)

const (
	// Cap admissions across unrelated domains as well as per site because
	// delegated paths provide no independent evidence of network diversity.
	maxDelegatedPeers = maximumPeers / 4
	maxPeersPerSite   = 2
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

// A standby proof cannot crowd out new discoveries. Direct host evidence
// remains useful for STUN even when a particular Origin was refused.
func evictionCandidate(peers map[string]peer, now time.Time) string {
	var oldest string
	admitted := make(map[uint64]map[string]bool)
	for id, entry := range peers {
		if int64(entry.d.ExpiresAt) <= now.Unix() {
			return id
		}
		if entry.host.publicIP.IsValid() && entry.host.until.After(now) {
			continue
		}
		if entry.relay.until.After(now) {
			if entry.relay.delegatedSite == "" {
				continue
			}
			gen := entry.relay.scope.Generation
			if _, seen := admitted[gen]; !seen {
				admitted[gen] = delegatedAdmissions(peers, gen, now)
			}
			if admitted[gen][id] {
				continue
			}
		}
		if oldest == "" || entry.d.ExpiresAt < peers[oldest].d.ExpiresAt {
			oldest = id
		}
	}
	return oldest
}

// DeferRegistration lets a verified standby take precedence. The signed
// identity, origin proof and the server's retry deadline remain independent.
func (p *Pool) DeferRegistration(generation uint64, identity string, retryAt time.Time) {
	if p == nil || retryAt.IsZero() {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	entry := p.peers[identity]
	if entry.relay.delegatedSite == "" || entry.relay.scope.Generation != generation || !retryAt.After(entry.relay.priorityAt) {
		return
	}
	entry.relay.priorityAt = retryAt
	p.peers[identity] = entry
}

// A quota is a property of the current set, never a failed probe. Rank all
// origins together so changing the frontend cannot multiply the allowance.
func delegatedAdmissions(peers map[string]peer, generation uint64, now time.Time) map[string]bool {
	var ready []string
	for id, entry := range peers {
		r := entry.relay
		// Keep a cooling last resort if there is spare capacity. The sender
		// enforces Retry-After, including when every route is cooling.
		if r.scope.Generation == generation && r.delegatedSite != "" && r.until.After(now) &&
			int64(entry.d.ExpiresAt) > now.Unix() {
			ready = append(ready, id)
		}
	}
	if len(ready) == 0 {
		return nil
	}
	slices.SortFunc(ready, func(a, b string) int {
		if n := peers[a].relay.priorityAt.Compare(peers[b].relay.priorityAt); n != 0 {
			return n
		}
		return strings.Compare(a, b)
	})
	sites := make(map[string]int)
	admitted := make(map[string]bool)
	for _, id := range ready {
		site := peers[id].relay.delegatedSite
		if sites[site] == maxPeersPerSite {
			continue
		}
		sites[site]++
		admitted[id] = true
		if len(admitted) == maxDelegatedPeers {
			break
		}
	}
	return admitted
}
