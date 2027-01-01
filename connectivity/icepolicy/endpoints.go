// Package icepolicy owns trusted, transport-independent ICE selection policy.
// Construct pools only from build, deployment, or explicit local configuration.
package icepolicy

import (
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"net/netip"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/windshare/windshare/core/networkendpoint"
)

const (
	EndpointsPerProfile     = 2
	EndpointsPerWave        = 4
	MaximumCatalogEndpoints = 512
	EndpointFailureCooldown = 30 * time.Second
	ProfileSuccessAge       = 15 * time.Minute
)

var ErrConfiguration = errors.New("invalid trusted ICE endpoint configuration")

// Origin is assigned by the catalog builder. A local JSON catalog cannot
// claim its entries came from a verified directory.
type Origin uint8

const (
	OriginUnspecified Origin = iota
	OriginBuiltin
	OriginDirectory
)

type Endpoint struct {
	ID            string `json:"id"`
	URL           string `json:"url"`
	Region        string `json:"region"`
	FailureDomain string `json:"failureDomain"`
	Provider      string `json:"provider"`
	Family        string `json:"family"`
	Trust         string `json:"trust"`
	Priority      int    `json:"priority"`
	Enabled       bool   `json:"enabled"`
	Origin        Origin `json:"-"`
}

func (e Endpoint) SupportsFamilies(ipv4, ipv6 bool) bool {
	switch e.Family {
	case "ipv4":
		return ipv4
	case "ipv6":
		return ipv6
	case "any":
		return ipv4 || ipv6
	default:
		return false
	}
}

// ICEEndpointPool owns its entries. Every URL is canonical and literal addresses
// are restricted to their matching family, including disabled catalog entries.
type ICEEndpointPool struct{ endpoints []Endpoint }

func NewICEEndpointPool(entries []Endpoint) (ICEEndpointPool, error) {
	if len(entries) > MaximumCatalogEndpoints {
		return ICEEndpointPool{}, ErrConfiguration
	}
	seen := make(map[string]bool, len(entries))
	normalized := slices.Clone(entries)
	for i := range normalized {
		endpoint := &normalized[i]
		if seen[endpoint.ID] || !endpoint.normalize() {
			return ICEEndpointPool{}, ErrConfiguration
		}
		seen[endpoint.ID] = true
	}
	return ICEEndpointPool{endpoints: normalized}, nil
}

// ParseLocalConfiguration never resolves or contacts an endpoint.
func ParseLocalConfiguration(data []byte) (ICEEndpointPool, error) {
	var entries []Endpoint
	if err := json.Unmarshal(data, &entries); err != nil {
		return ICEEndpointPool{}, fmt.Errorf("%w: %w", ErrConfiguration, err)
	}
	return NewICEEndpointPool(entries)
}

func (endpoint *Endpoint) normalize() bool {
	if endpoint.ID == "" || endpoint.Priority < 0 {
		return false
	}
	switch endpoint.Trust {
	case "reviewed", "local", "community":
		return endpoint.normalizeTarget()
	case "unreviewed":
		return !endpoint.Enabled && endpoint.normalizeTarget()
	default:
		return false
	}
}

// Directory IDs depend on the canonical target, while local catalogs supply IDs.
func (endpoint *Endpoint) normalizeTarget() bool {
	canonical, err := networkendpoint.NormalizeSTUN(endpoint.URL)
	if err != nil || !endpoint.SupportsFamilies(true, true) {
		return false
	}
	// A catalog can leave DNS names unconstrained. A literal only works on
	// its own family, even when signed metadata carries no family hint.
	if target, err := netip.ParseAddrPort(strings.TrimPrefix(canonical, "stun:")); err == nil {
		ip := target.Addr().Unmap()
		if !endpoint.SupportsFamilies(ip.Is4(), ip.Is6()) {
			return false
		}
		if ip.Is4() {
			endpoint.Family = "ipv4"
		} else {
			endpoint.Family = "ipv6"
		}
	}
	endpoint.URL = canonical
	return true
}

type SelectionRequest struct {
	NetworkGenerationID string
	WaveID              string
	Sequence            uint64
	Now                 time.Time
	UsedEndpointIDs     []string
	UsedFailureDomains  []string
	IPv4                bool
	IPv6                bool
}

// Both families share a single wave and endpoint budget on a dual-stack host.
func NewSelectionRequest(generation uint64, waveStarted time.Time, sequence uint64, now time.Time, addresses []netip.Addr) SelectionRequest {
	request := SelectionRequest{
		NetworkGenerationID: strconv.FormatUint(generation, 10), WaveID: strconv.FormatInt(waveStarted.UnixNano(), 10),
		Sequence: sequence, Now: now,
	}
	for _, ip := range addresses {
		ip = ip.Unmap()
		request.IPv4 = request.IPv4 || ip.Is4()
		request.IPv6 = request.IPv6 || ip.Is6()
	}
	return request
}

type EndpointFact struct {
	EndpointID  string
	FailedUntil time.Time
}
type ProfileFact struct {
	ProfileID               string
	ServerReflexiveProduced bool
	EndpointIDs             []string
	ObservedAt              time.Time
}
type GenerationFacts struct {
	NetworkGenerationID string
	Endpoints           []EndpointFact
	Profiles            []ProfileFact
}

// AttemptICEProfile is a snapshot: accessors copy slices so a live attempt cannot
// change configuration when the owner's pool or observations change.
type AttemptICEProfile struct {
	id, generation     string
	selectedAtSequence uint64
	endpoints          []Endpoint
}

func (p AttemptICEProfile) ID() string                  { return p.id }
func (p AttemptICEProfile) NetworkGenerationID() string { return p.generation }
func (p AttemptICEProfile) EndpointCount() int          { return len(p.endpoints) }
func (p AttemptICEProfile) Endpoints() []Endpoint       { return slices.Clone(p.endpoints) }
func (p AttemptICEProfile) EndpointIDs() []string {
	out := make([]string, len(p.endpoints))
	for i, e := range p.endpoints {
		out[i] = e.ID
	}
	return out
}
func (p AttemptICEProfile) URLs() []string {
	out := make([]string, len(p.endpoints))
	for i, e := range p.endpoints {
		out[i] = e.URL
	}
	return out
}
func (p AttemptICEProfile) FailureDomains() []string {
	out := make([]string, len(p.endpoints))
	for i, e := range p.endpoints {
		out[i] = e.FailureDomain
	}
	return out
}

// A replacement allocation may lose a family within the same generation.
// Keep the profile identity only when its generation and membership survive.
func RebindAttemptProfile(profile AttemptICEProfile, request SelectionRequest, facts GenerationFacts) AttemptICEProfile {
	endpoints := make([]Endpoint, 0, len(profile.endpoints))
	for _, endpoint := range profile.endpoints {
		if endpointEligible(endpoint, request, facts, nil, nil) {
			endpoints = append(endpoints, endpoint)
		}
	}
	if profile.generation == request.NetworkGenerationID && len(endpoints) == len(profile.endpoints) {
		return profile
	}
	// Rechecking the same membership on consecutive retries should produce
	// one identity per generation, regardless of which retry observed it.
	request.Sequence = profile.selectedAtSequence
	return profileFromEndpoints(endpoints, request)
}

func profileFromEndpoints(endpoints []Endpoint, request SelectionRequest) AttemptICEProfile {
	ids := make([]string, len(endpoints))
	for i, endpoint := range endpoints {
		ids[i] = endpoint.ID
	}
	seed := request.NetworkGenerationID + "|" + request.WaveID
	return AttemptICEProfile{
		id:         fmt.Sprintf("ice-%08x", policyHash(seed+"|"+strconv.FormatUint(request.Sequence, 10)+"|"+strings.Join(ids, ","))),
		generation: request.NetworkGenerationID, selectedAtSequence: request.Sequence, endpoints: endpoints,
	}
}

func SelectAttemptProfile(pool ICEEndpointPool, request SelectionRequest, facts GenerationFacts) AttemptICEProfile {
	used := make(map[string]bool)
	domains := make(map[string]bool)
	for _, id := range request.UsedEndpointIDs {
		used[id] = true
	}
	for _, domain := range request.UsedFailureDomains {
		if domain != "" {
			domains[domain] = true
		}
	}
	remaining := min(EndpointsPerProfile, max(0, EndpointsPerWave-len(used)))
	candidates := make([]Endpoint, 0, len(pool.endpoints))
	for _, endpoint := range pool.endpoints {
		if endpointEligible(endpoint, request, facts, used, domains) {
			candidates = append(candidates, endpoint)
		}
	}
	seed := request.NetworkGenerationID + "|" + request.WaveID
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].Trust != candidates[j].Trust {
			return trustRank(candidates[i].Trust) > trustRank(candidates[j].Trust)
		}
		left, right := successfulProfileMember(candidates[i].ID, request, facts), successfulProfileMember(candidates[j].ID, request, facts)
		if left != right {
			return left
		}
		return endpointLess(candidates[i], candidates[j], seed)
	})
	selected := make([]Endpoint, 0, remaining)
	for len(candidates) > 0 && len(selected) < remaining {
		index := diverseEndpointIndex(candidates, selected)
		selected = append(selected, candidates[index])
		candidates = append(candidates[:index], candidates[index+1:]...)
	}
	return profileFromEndpoints(selected, request)
}

func endpointEligible(endpoint Endpoint, request SelectionRequest, facts GenerationFacts, used, domains map[string]bool) bool {
	if !endpoint.Enabled || used[endpoint.ID] || !endpoint.SupportsFamilies(request.IPv4, request.IPv6) {
		return false
	}
	// A backup explores a new failure domain when that fact is known.
	if endpoint.FailureDomain != "" && domains[endpoint.FailureDomain] {
		return false
	}
	if facts.NetworkGenerationID != request.NetworkGenerationID {
		return true
	}
	for _, fact := range facts.Endpoints {
		if fact.EndpointID == endpoint.ID && request.Now.Before(fact.FailedUntil) {
			return false
		}
	}
	return true
}
func endpointLess(a, b Endpoint, seed string) bool {
	if a.Trust != b.Trust {
		return trustRank(a.Trust) > trustRank(b.Trust)
	}
	if a.Priority != b.Priority {
		return a.Priority > b.Priority
	}
	ah, bh := policyHash(seed+"|"+a.ID), policyHash(seed+"|"+b.ID)
	if ah != bh {
		return ah < bh
	}
	return a.ID < b.ID
}

func successfulProfileMember(endpoint string, request SelectionRequest, facts GenerationFacts) bool {
	if facts.NetworkGenerationID != request.NetworkGenerationID {
		return false
	}
	for _, profile := range facts.Profiles {
		if !profile.ServerReflexiveProduced || profile.ObservedAt.After(request.Now) || request.Now.Sub(profile.ObservedAt) > ProfileSuccessAge {
			continue
		}
		if slices.Contains(profile.EndpointIDs, endpoint) {
			return true
		}
	}
	return false
}
func diverseEndpointIndex(candidates, selected []Endpoint) int {
	if len(selected) == 0 {
		return 0
	}
	index, best := 0, -1
	for i, endpoint := range candidates {
		if trustRank(endpoint.Trust) < trustRank(candidates[0].Trust) {
			continue
		}
		score := 0
		if endpoint.FailureDomain != "" && endpoint.FailureDomain != selected[0].FailureDomain {
			score += 2
		}
		if endpoint.Region != "" && endpoint.Region != selected[0].Region {
			score++
		}
		if endpoint.Provider != "" && endpoint.Provider != selected[0].Provider {
			score += 4
		}
		if score > best {
			index, best = i, score
		}
	}
	return index
}
func trustRank(trust string) int {
	switch trust {
	case "reviewed":
		return 3
	case "local":
		return 2
	case "community":
		return 1
	default:
		return 0
	}
}
func policyHash(value string) uint32 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(value))
	return h.Sum32()
}
