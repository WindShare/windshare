// Package relayplan makes bounded, deterministic relay choices from supplied facts.
package relayplan

import (
	"errors"
	"slices"
	"time"

	"github.com/windshare/windshare/core/networkendpoint"
	"github.com/windshare/windshare/core/nodedirectory"
)

const (
	MaximumEndpoints           = 8
	MaximumNetworkCandidates   = 4
	TargetNetworkRegistrations = 2
	MaximumConcurrentAttempts  = 4
	ObservationAge             = 15 * time.Minute
)

var ErrConfiguration = errors.New("invalid relay plan")

type Source string

const (
	Official   Source = "official"
	Configured Source = "configured"
	Community  Source = "community"
)

type Tier string

const (
	TierConfigured                 Tier = "configured"
	TierOfficialActive             Tier = "official_active"
	TierOfficialCanary             Tier = "official_canary"
	TierOfficialDeferred           Tier = "official_deferred"
	TierOfficialCanaryDeferred     Tier = "official_canary_deferred"
	TierCommunityNamed             Tier = "community_named"
	TierCommunityIPLiteral         Tier = "community_ip_literal"
	TierCommunityNamedDeferred     Tier = "community_named_deferred"
	TierCommunityIPLiteralDeferred Tier = "community_ip_literal_deferred"
)

type Candidate struct {
	URL      string
	Identity string
	Alias    string
	Zone     string
	Region   string
	Provider string
	Operator string
	history  registrationHistory
	// The actual primary may differ after racing. Retain the original order
	// across startup waves for otherwise equivalent backup candidates.
	planRank         int
	ObservedDuration time.Duration
	// Signed directory sustainable capacity for official candidates; unused for community peers.
	CapacityMbps uint32
	Canary       bool
	Source       Source
	// Community failure domains come from local route observations, never gossip hints.
	FailureDomain string
	Verified      bool
	IPLiteral     bool
	// ProbeFailed marks a community candidate whose scoped live probe failed
	// recently, keeping it behind unmeasured peers even after short backoff expires.
	ProbeFailed   bool
	CooldownUntil time.Time
	ServerRetryAt time.Time
}

// ObservedHandshake returns the recent admitted handshake duration used for
// ranking, reporting false when the candidate was unmeasured or last failed.
func (c Candidate) ObservedHandshake() (time.Duration, bool) {
	if c.history != recentlyAdmitted {
		return 0, false
	}
	return max(c.ObservedDuration, 0), true
}

func (c Candidate) HistoryState() string {
	switch c.history {
	case recentlyAdmitted:
		return "admitted"
	case recentlyFailed:
		return "failed"
	default:
		return "unmeasured"
	}
}

// Tier classifies a candidate's scheduling and startup-wave tier from its
// source, canary or IP-literal class, and server-requested backoff state.
func (c Candidate) Tier() Tier {
	deferred := !c.ServerRetryAt.IsZero()
	switch c.Source {
	case Configured:
		return TierConfigured
	case Community:
		switch {
		case c.IPLiteral && deferred:
			return TierCommunityIPLiteralDeferred
		case c.IPLiteral:
			return TierCommunityIPLiteral
		case deferred:
			return TierCommunityNamedDeferred
		default:
			return TierCommunityNamed
		}
	default:
		switch {
		case c.Canary && deferred:
			return TierOfficialCanaryDeferred
		case c.Canary:
			return TierOfficialCanary
		case deferred:
			return TierOfficialDeferred
		default:
			return TierOfficialActive
		}
	}
}

// WithRegistrationFailure marks a candidate copy as failed so live backup
// arbitration within the same share applies the same ranking rule as Build.
func (c Candidate) WithRegistrationFailure() Candidate {
	c.history = recentlyFailed
	c.ObservedDuration = 0
	return c
}

// WithoutRegistrationFailure clears a failed state once a candidate completes
// a registration handshake, without inventing a measured duration sample.
func (c Candidate) WithoutRegistrationFailure() Candidate {
	if c.history == recentlyFailed {
		c.history = unmeasured
		c.ObservedDuration = 0
	}
	return c
}

type registrationHistory int8

const (
	recentlyFailed   registrationHistory = -1
	unmeasured       registrationHistory = 0
	recentlyAdmitted registrationHistory = 1
)

type CooldownReason string

const (
	CooldownNone             CooldownReason = ""
	CooldownServerBackoff    CooldownReason = "server_backoff"
	CooldownNodeRejected     CooldownReason = "node_rejected"
	CooldownTransportFailure CooldownReason = "transport_failure"
)

type Observation struct {
	Identity          string
	NetworkGeneration string
	At                time.Time
	Admitted          bool
	Duration          time.Duration
	CooldownUntil     time.Time
	CooldownReason    CooldownReason
	ServerRetryAt     time.Time
}

func (o Observation) hasRecentHistory(now time.Time) bool {
	return !o.At.IsZero() && now.Sub(o.At) <= ObservationAge
}

// ExpiredAt keeps a server deadline binding across shares without extending
// the lifetime of a handshake sample used for ranking.
func (o Observation) ExpiredAt(now time.Time) bool {
	return !o.hasRecentHistory(now) && !o.ServerRetryAt.After(now)
}

// ActiveAt projects historical deadlines into the current scheduling decision.
func (o Observation) ActiveAt(now time.Time) Observation {
	if !o.CooldownUntil.After(now) {
		o.CooldownUntil = time.Time{}
		o.CooldownReason = CooldownNone
	}
	if !o.ServerRetryAt.After(now) {
		o.ServerRetryAt = time.Time{}
	}
	return o
}

type Policy struct {
	ConfiguredOnly bool
	// Only measured pair coverage permits preferring two global nodes for a
	// global primary. Exit-location guesses cannot establish receiver reachability.
	GlobalPairCoversMainland bool
	Admit                    func(nodedirectory.Node) bool
}

type Input struct {
	Configured []string
	Community  []Candidate
	// Discovery origins can advertise other relays without providing one.
	CommunitySeeds []string
	Directory      nodedirectory.Payload
	SelectionSeed  string
	// ShareSequence spreads cold official registrations without rotating
	// known-good routes or the community pool on successive shares.
	ShareSequence     uint64
	Observations      []Observation
	NetworkGeneration string
	Now               time.Time
	Policy            Policy
}

type Filter struct{ Endpoint, Reason string }
type Decision struct {
	DirectoryGeneration uint64
	DirectorySerial     uint64
	NetworkGeneration   string
	ShareSequence       uint64
	ConfiguredOnly      bool
	Candidates          []string
	Filters             []Filter
	CooldownFallback    bool
}

type Plan struct {
	Configured     []Candidate
	Network        []Candidate
	Standby        []Candidate
	DiscoverySeeds []string
	Policy         Policy
	Decision       Decision
}

// DirectoryCandidates returns every directory-sourced candidate in startup wave
// order (initial Network followed by canary Standby) so consumers that classify
// or coordinate official relays cannot overlook the standby wave.
func (p Plan) DirectoryCandidates() []Candidate {
	return slices.DeleteFunc(p.NetworkCandidates(), func(c Candidate) bool { return c.Source != Official })
}
func (p Plan) NetworkCandidates() []Candidate { return slices.Concat(p.Network, p.Standby) }

func Build(input Input) (Plan, error) {
	plan := Plan{Policy: input.Policy, Decision: Decision{DirectoryGeneration: input.Directory.Generation,
		DirectorySerial: input.Directory.Serial, NetworkGeneration: input.NetworkGeneration, ShareSequence: input.ShareSequence, ConfiguredOnly: input.Policy.ConfiguredOnly}}
	if len(input.Configured) > MaximumEndpoints {
		return Plan{}, ErrConfiguration
	}
	seen := map[string]bool{}
	order := newSelectionOrder(input)
	for _, raw := range input.Configured {
		endpoint, err := networkendpoint.NormalizeRelay(raw)
		if err != nil {
			return Plan{}, err
		}
		if seen[endpoint.IdentityURL] {
			return Plan{}, ErrConfiguration
		}
		seen[endpoint.IdentityURL] = true
		plan.Configured = append(plan.Configured, Candidate{URL: raw, Identity: endpoint.IdentityURL, Source: Configured,
			ServerRetryAt: order.facts[endpoint.IdentityURL].ServerRetryAt})
	}
	available := min(MaximumNetworkCandidates, MaximumEndpoints-len(plan.Configured))
	if input.Policy.ConfiguredOnly || available == 0 {
		return finish(plan), nil
	}
	var ready, cooled []Candidate
	for _, node := range input.Directory.Nodes {
		endpoint, err := networkendpoint.NormalizeRelay(node.Relay)
		if err != nil {
			return Plan{}, err
		}
		reason := ""
		switch {
		case seen[endpoint.IdentityURL]:
			reason = "configured_or_duplicate"
		case !node.HasRole("relay"):
			reason = "relay_disabled"
		case node.Status == nodedirectory.Draining:
			reason = "draining"
		case input.Policy.Admit != nil && !input.Policy.Admit(node):
			reason = "admission_policy"
		}
		// A current directory identity keeps its source even when its role is disabled.
		seen[endpoint.IdentityURL] = true
		if reason != "" {
			plan.Decision.Filters = append(plan.Decision.Filters, Filter{Endpoint: node.Relay, Reason: reason})
			continue
		}
		candidate := Candidate{Source: Official, URL: node.Relay, Identity: endpoint.IdentityURL, Alias: node.Alias, Zone: node.Zone,
			Region: node.Region, Provider: node.Provider, Operator: node.Operator, CapacityMbps: node.CapacityMbps, Canary: node.Status == nodedirectory.Canary}
		fact := order.applyHistory(&candidate)
		if !fact.CooldownUntil.IsZero() || !fact.ServerRetryAt.IsZero() {
			candidate.CooldownUntil, candidate.ServerRetryAt = fact.CooldownUntil, fact.ServerRetryAt
			cooled = append(cooled, candidate)
		} else {
			ready = append(ready, candidate)
		}
	}
	directoryWaits := order.selectNetwork(&plan, available, ready, cooled)
	communityWaits := plan.addCommunity(input.Community, available, seen, order)
	plan.reserveRetries(directoryWaits, communityWaits, available, order)
	return finish(plan), nil
}

func finish(plan Plan) Plan {
	for _, candidate := range plan.Configured {
		plan.Decision.Candidates = append(plan.Decision.Candidates, candidate.URL)
	}
	for _, candidate := range plan.Network {
		plan.Decision.Candidates = append(plan.Decision.Candidates, candidate.URL)
	}
	return plan
}

func BackupIndex(primary Candidate, candidates []Candidate, policy Policy) int {
	return backupIndex(primary, candidates, policy, nil)
}

func backupIndex(primary Candidate, candidates []Candidate, policy Policy, eligible func(Candidate) bool) int {
	// A healthy or unmeasured backup outranks a recent failure even if that
	// failure has a better zone. Admission reuses the same decision after racing.
	const (
		otherOperator = 1 << iota
		otherProvider
		pairZone
		notCanary
		withoutFailure
	)
	best, score := 0, -1
	preferredZone := "global"
	if primary.Zone == "global" && !policy.GlobalPairCoversMainland {
		preferredZone = "cn"
	}
	for index, candidate := range candidates {
		if eligible != nil && !eligible(candidate) {
			continue
		}
		value := 0
		if candidate.history != recentlyFailed {
			value += withoutFailure
		}
		if !candidate.Canary {
			value += notCanary
		}
		if candidate.Zone == preferredZone {
			value += pairZone
		}
		if candidate.Provider != "" && candidate.Provider != primary.Provider {
			value += otherProvider
		}
		if candidate.Operator != "" && candidate.Operator != primary.Operator {
			value += otherOperator
		}
		if value > score || (value == score && candidate.planRank < candidates[best].planRank) {
			best, score = index, value
		}
	}
	return best
}
