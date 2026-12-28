package icepolicy

import "github.com/windshare/windshare/core/nodedirectory"

const ExistingDefaultSTUNServer = "stun:stun.l.google.com:19302"

const CloudflareSTUNServer = "stun:stun.cloudflare.com:3478"
const TwilioSTUNServer = "stun:global.stun.twilio.com:3478"

// Static priority tiers keep healthy active directory nodes ahead of canary
// and draining nodes, signed public STUN, and embedded fallbacks, while
// allowing runtime profile success to override static order.
const (
	DirectoryNodeSTUNPriority     = 4
	DirectoryCanarySTUNPriority   = 3
	DirectoryDrainingSTUNPriority = 2
	DirectoryPublicSTUNPriority   = 1
	FallbackSTUNPriority          = 0
)

func directoryNodeSTUNPriority(status nodedirectory.Status) int {
	switch status {
	case nodedirectory.Active:
		return DirectoryNodeSTUNPriority
	case nodedirectory.Canary:
		return DirectoryCanarySTUNPriority
	default:
		return DirectoryDrainingSTUNPriority
	}
}

// Provider-published endpoints are fallbacks, not mainland reachability claims.
func DefaultPool() ICEEndpointPool {
	pool, _ := NewICEEndpointPool([]Endpoint{
		{ID: "shipped-google-stun", URL: ExistingDefaultSTUNServer, Provider: "google", FailureDomain: "google-stun", Family: "any", Trust: "reviewed", Priority: FallbackSTUNPriority, Enabled: true, Origin: OriginBuiltin},
		{ID: "public-cloudflare-stun", URL: CloudflareSTUNServer, Provider: "cloudflare", FailureDomain: "cloudflare-stun", Family: "any", Trust: "reviewed", Priority: FallbackSTUNPriority, Enabled: true, Origin: OriginBuiltin},
		{ID: "public-twilio-stun", URL: TwilioSTUNServer, Provider: "twilio", FailureDomain: "twilio-stun", Family: "any", Trust: "reviewed", Priority: FallbackSTUNPriority, Enabled: true, Origin: OriginBuiltin},
	})
	return pool
}

// WithCommunity appends valid, non-colliding community endpoints up to the
// catalog limit. Invalid or colliding entries are skipped individually so a
// single malformed peer record cannot discard healthy community STUN servers.
func (pool ICEEndpointPool) WithCommunity(entries []Endpoint) ICEEndpointPool {
	if len(entries) == 0 || len(pool.endpoints) >= MaximumCatalogEndpoints {
		return pool
	}
	seenURL := make(map[string]bool, len(pool.endpoints))
	seenID := make(map[string]bool, len(pool.endpoints))
	for _, e := range pool.endpoints {
		seenURL[e.URL] = true
		seenID[e.ID] = true
	}
	all := make([]Endpoint, len(pool.endpoints), min(MaximumCatalogEndpoints, len(pool.endpoints)+len(entries)))
	copy(all, pool.endpoints)
	for _, e := range entries {
		if len(all) >= MaximumCatalogEndpoints {
			break
		}
		if e.Trust != "community" || seenID[e.ID] {
			continue
		}
		if !e.normalize() || seenURL[e.URL] {
			continue
		}
		all = append(all, e)
		seenURL[e.URL] = true
		seenID[e.ID] = true
	}
	if len(all) == len(pool.endpoints) {
		return pool
	}
	return ICEEndpointPool{endpoints: all}
}

// DirectoryPool consumes only an application's currently trusted snapshot.
// A shared target inherits all metadata from its highest-priority source.
// Directory order breaks ties, including when the catalog is full.
func DirectoryPool(directory nodedirectory.Payload) ICEEndpointPool {
	fallbacks := DefaultPool()
	targets := len(directory.PublicSTUN)
	for i := range directory.Nodes {
		targets += len(directory.Nodes[i].STUN)
	}
	if targets == 0 {
		return fallbacks
	}
	entries := make([]Endpoint, 0, min(MaximumCatalogEndpoints, targets+len(fallbacks.endpoints)))
	byURL := make(map[string]int, min(MaximumCatalogEndpoints, targets))
	add := func(entry Endpoint) bool {
		entry.Origin = OriginDirectory
		entry.Trust = "reviewed"
		entry.Enabled = true
		entry.Family = "any"
		if !entry.normalizeTarget() {
			// Overflow cannot invalidate an already complete catalog.
			return len(entries) == MaximumCatalogEndpoints
		}
		if i, found := byURL[entry.URL]; found {
			if entry.Priority > entries[i].Priority {
				entry.ID = entries[i].ID
				entries[i] = entry
			}
		} else if len(entries) < MaximumCatalogEndpoints {
			entry.ID = "directory:" + entry.URL
			byURL[entry.URL] = len(entries)
			entries = append(entries, entry)
		}
		return true
	}
	for _, node := range directory.Nodes {
		if !node.HasRole("stun") {
			continue
		}
		priority := directoryNodeSTUNPriority(node.Status)
		domain := node.Operator + ":" + node.Provider + ":" + node.Region
		for _, url := range node.STUN {
			if !add(Endpoint{
				URL: url, Region: node.Region, Provider: node.Provider,
				FailureDomain: domain, Priority: priority,
			}) {
				return fallbacks
			}
		}
	}
	for _, endpoint := range directory.PublicSTUN {
		if !add(Endpoint{
			URL: endpoint.URL, Region: endpoint.Region, Provider: endpoint.Provider,
			FailureDomain: endpoint.FailureDomain, Priority: DirectoryPublicSTUNPriority,
		}) {
			return fallbacks
		}
	}
	for _, fallback := range fallbacks.endpoints {
		if _, found := byURL[fallback.URL]; !found && len(entries) < MaximumCatalogEndpoints {
			entries = append(entries, fallback)
		}
	}
	return ICEEndpointPool{endpoints: entries}
}
