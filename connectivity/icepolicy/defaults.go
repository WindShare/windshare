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
		if canonical, ok := e.normalize(); ok {
			seenURL[canonical] = true
		} else {
			seenURL[e.URL] = true
		}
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
		canonical, ok := e.normalize()
		if !ok || seenURL[canonical] {
			continue
		}
		all = append(all, e)
		seenURL[canonical] = true
		seenID[e.ID] = true
	}
	if len(all) == len(pool.endpoints) {
		return pool
	}
	return ICEEndpointPool{endpoints: all}
}

// DirectoryPool consumes only an application's currently trusted snapshot.
// Directory entries are deduplicated ahead of fallbacks so signed metadata and
// priority win when a URL also appears in the embedded fallback set.
func DirectoryPool(directory nodedirectory.Payload) ICEEndpointPool {
	if len(directory.Nodes) == 0 && len(directory.PublicSTUN) == 0 {
		return DefaultPool()
	}
	var entries []Endpoint
	seen := map[string]bool{}
	add := func(entry Endpoint) {
		if len(entries) >= MaximumCatalogEndpoints {
			return
		}
		key := entry.URL
		if canonical, ok := entry.normalize(); ok {
			key = canonical
			if entry.Origin == OriginDirectory {
				entry.ID = "directory:" + canonical
			}
		}
		if seen[key] {
			return
		}
		seen[key] = true
		entries = append(entries, entry)
	}
	for _, node := range directory.Nodes {
		if !node.HasRole("stun") {
			continue
		}
		priority := directoryNodeSTUNPriority(node.Status)
		for _, url := range node.STUN {
			add(Endpoint{
				Origin: OriginDirectory, ID: "directory:" + url, URL: url, Region: node.Region, Provider: node.Provider,
				FailureDomain: node.Operator + ":" + node.Provider + ":" + node.Region,
				Family:        "any", Trust: "reviewed", Priority: priority, Enabled: true,
			})
		}
	}
	for _, endpoint := range directory.PublicSTUN {
		add(Endpoint{
			Origin: OriginDirectory, ID: "directory:" + endpoint.URL, URL: endpoint.URL, Region: endpoint.Region, Provider: endpoint.Provider,
			FailureDomain: endpoint.FailureDomain, Family: "any", Trust: "reviewed",
			Priority: DirectoryPublicSTUNPriority, Enabled: true,
		})
	}
	for _, fallback := range DefaultPool().endpoints {
		add(fallback)
	}
	pool, err := NewICEEndpointPool(entries)
	if err != nil {
		return DefaultPool()
	}
	return pool
}
