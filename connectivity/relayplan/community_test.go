package relayplan

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/windshare/windshare/core/networkendpoint"
	"github.com/windshare/windshare/core/nodedirectory"
)

func TestCommunitySeedsOnlySupplementSelectedRegistrations(t *testing.T) {
	const seed = "https://seed.example"
	node := planNode(0, "global")
	in := Input{Directory: nodedirectory.Payload{Nodes: []nodedirectory.Node{node}}, CommunitySeeds: []string{node.Relay, seed}}
	in.Policy.Admit = func(nodedirectory.Node) bool { return false }
	if p := selected(t, in); len(p.NetworkCandidates()) != 0 || len(p.DiscoverySeeds) != 0 {
		t.Fatalf("filtered directory must still bootstrap: %+v", p)
	}
	in.Configured = []string{"https://own.example"}
	if p := selected(t, in); len(p.Network) != 0 || !slices.Equal(p.DiscoverySeeds, []string{seed}) {
		t.Fatalf("only independent discovery origins may supplement configured registration: %+v", p)
	}
	in.Policy.ConfiguredOnly = true
	if p := selected(t, in); len(p.NetworkCandidates()) != 0 || len(p.DiscoverySeeds) != 0 {
		t.Fatalf("configured-only plan included discovery: %+v", p)
	}
	in.Policy = Policy{}
	in.Configured = nil
	in.Community = []Candidate{{Source: Community, URL: "https://peer.example"}}
	if p := selected(t, in); len(p.DiscoverySeeds) != 0 || len(p.NetworkCandidates()) != 2 || p.Network[1].URL != in.Community[0].URL {
		t.Fatalf("known peers should supersede seeds: %+v", p)
	}
}

func TestCommunityDiscoveryFollowsEligibilityAcrossStartupWaves(t *testing.T) {
	const seed = "https://seed.example"
	node := planNode(0, "global")
	cached := Candidate{Source: Community, URL: "https://cached.example", Verified: true}
	in := Input{
		Now: time.Now(), NetworkGeneration: "wifi",
		Directory:      nodedirectory.Payload{Nodes: []nodedirectory.Node{node}},
		Community:      []Candidate{cached},
		CommunitySeeds: []string{cached.URL, node.Relay, seed},
	}
	backoff := communityObservation(t, in, cached.URL)
	backoff.ServerRetryAt = in.Now.Add(time.Minute)
	in.Observations = []Observation{backoff}
	if p := selected(t, in); !slices.Equal(p.DiscoverySeeds, []string{seed}) {
		t.Fatalf("server backoff should allow only independent seeds: %+v", p)
	}
	communityOnly := in
	communityOnly.Directory = nodedirectory.Payload{}
	communityOnly.CommunitySeeds = []string{cached.URL, seed}
	p := selected(t, communityOnly)
	if len(p.Network) != 1 || !p.Network[0].ServerRetryAt.Equal(backoff.ServerRetryAt) ||
		len(p.UncooledCommunityCandidates()) != 0 || !slices.Equal(p.DiscoverySeeds, []string{seed}) {
		t.Fatalf("deferred retry must neither block nor win discovery: %+v", p)
	}

	// An unverified IP relay can still run in a later wave.
	standby := Candidate{Source: Community, URL: "https://1.1.1.1"}
	in.Community = append(in.Community, standby)
	if p := selected(t, in); len(p.DiscoverySeeds) != 0 || len(p.Standby) != 2 || p.Standby[0].URL != standby.URL ||
		p.Standby[1].URL != cached.URL || !p.Standby[1].ServerRetryAt.Equal(backoff.ServerRetryAt) {
		t.Fatalf("standby relay should supersede discovery: %+v", p)
	}

	in.Community = []Candidate{{Source: Community, URL: node.Relay}}
	in.CommunitySeeds = []string{node.Relay, seed}
	if p := selected(t, in); !slices.Equal(p.DiscoverySeeds, []string{seed}) {
		t.Fatalf("duplicate directory identity blocked discovery: %+v", p)
	}
}

func TestColdReferralSampleKeepsDirectSeedWithinVerificationBudget(t *testing.T) {
	const seed = "https://z.example"
	in := Input{CommunitySeeds: []string{seed}}
	for _, url := range []string{"https://a.example", "https://b.example", "https://c.example", seed} {
		in.Community = append(in.Community, Candidate{Source: Community, URL: url})
	}
	if plan := selected(t, in); plan.Network[0].URL != seed || plan.Network[0].Verified {
		t.Fatalf("direct relay excluded or trusted before verification: %+v", plan)
	}
	in.Community[0].Verified = true
	if plan := selected(t, in); !plan.Network[0].Verified {
		t.Fatalf("direct seed outranked an already verified peer: %+v", plan)
	}
}

func TestCommunityDiversityPreservesRankingAndBoundsStandby(t *testing.T) {
	in := Input{Now: time.Now(), NetworkGeneration: "1"}
	for _, name := range []string{"a", "b", "c", "d", "e", "f"} {
		in.Community = append(in.Community, Candidate{URL: "https://" + name + ".example.org", Source: Community, Verified: true, FailureDomain: "example.org"})
	}
	other := Candidate{URL: "https://z.example.net", Source: Community, Verified: true, FailureDomain: "example.net"}
	in.Community = append(in.Community, other)
	got := selected(t, in)
	if len(got.Network) != TargetNetworkRegistrations || got.Network[1].URL != other.URL || len(got.Standby) != TargetNetworkRegistrations {
		t.Fatalf("diversity or standby budget lost: %+v", got)
	}
	for i, c := range in.Community {
		fact := communityObservation(t, in, c.URL)
		fact.Admitted = true
		fact.Duration = time.Duration(i+1) * DurationBucket
		in.Observations = append(in.Observations, fact)
	}
	if got := selected(t, in); got.Network[1].URL != in.Community[1].URL {
		t.Fatalf("diversity displaced faster peers: %+v", got)
	}
}

func TestCommunityReservePreservesOriginalIPFallback(t *testing.T) {
	a := Candidate{URL: "https://a.example.org", Source: Community, Verified: true}
	b := Candidate{URL: "https://b.example.org", Source: Community, Verified: true}
	warmName := Candidate{URL: "https://c.example.org", Source: Community, Verified: true}
	coldName := Candidate{URL: "https://cold.example.org", Source: Community}
	warmIP := Candidate{URL: "https://1.1.1.1", Source: Community, Verified: true}
	coldIP := Candidate{URL: "https://8.8.8.8", Source: Community}
	plan := selected(t, Input{Community: []Candidate{coldName, warmIP, b, coldIP, warmName, a}})
	if !slices.Equal(plan.Decision.Candidates, []string{a.URL, b.URL}) {
		t.Fatalf("initial registrations changed: %v", plan.Decision.Candidates)
	}
	var standby []string
	for _, c := range plan.Standby {
		standby = append(standby, c.URL)
	}
	if !slices.Equal(standby, []string{warmIP.URL, coldIP.URL, warmName.URL}) {
		t.Fatalf("standby order: %v", standby)
	}
}

func TestCommunityReserveDoesNotExtendColdProbes(t *testing.T) {
	for _, host := range []string{"n%d.example.org", "8.8.8.%d"} {
		var in Input
		for i := 1; i <= MaximumNetworkCandidates; i++ {
			in.Community = append(in.Community, Candidate{URL: fmt.Sprintf("https://"+host, i), Source: Community})
		}
		p := selected(t, in)
		if len(p.Network) != TargetNetworkRegistrations || len(p.Standby) != 0 || p.CommunityStandbySlots() != TargetNetworkRegistrations {
			t.Fatalf("cold %s consumed the reserve: %+v", host, p)
		}
		for i := range in.Community {
			in.Community[i].Verified = true
		}
		p = selected(t, in)
		if len(p.Standby) != TargetNetworkRegistrations || p.CommunityStandbySlots() != 0 {
			t.Fatalf("verified %s did not fill the reserve: %+v", host, p)
		}
	}
}

func TestCommunitySupplementAndFallback(t *testing.T) {
	peer := func(host string, verified bool) Candidate {
		return Candidate{URL: "https://" + host, Source: Community, Verified: verified, Zone: "cn", Alias: "pretend", CapacityMbps: 10000}
	}
	cold, warm, ip := peer("cold.example", false), peer("warm.example", true), peer("1.1.1.1", true)
	in := Input{Now: time.Now(), Directory: nodedirectory.Payload{Nodes: []nodedirectory.Node{planNode(0, "global"), planNode(1, "cn"), planNode(2, "global")}}, Community: []Candidate{ip, cold, warm}}
	p := selected(t, in)
	if len(p.Network) != 3 || p.Network[0].Source != Official || p.Network[1].Source != Official || p.Network[0].Zone == p.Network[1].Zone || p.Network[2].URL != warm.URL || p.Network[2].Alias != "" || p.Network[2].Zone != "" || p.Network[2].CapacityMbps != 0 {
		t.Fatal(p.Network)
	}
	if !p.Standby[len(p.Standby)-1].IPLiteral || len(p.DirectoryCandidates()) != 3 {
		t.Fatal(p.Standby)
	}
	in.Community = []Candidate{cold, ip}
	p = selected(t, in)
	if len(p.Network) != 3 || p.Network[2].URL != cold.URL || p.Network[2].Verified {
		t.Fatal(p.Network)
	}
	in.Directory = nodedirectory.Payload{}
	p = selected(t, in)
	if len(p.Network) != 1 || p.Network[0].URL != cold.URL || !p.Standby[0].IPLiteral {
		t.Fatal(p)
	}
	in.Configured = []string{cold.URL}
	p = selected(t, in)
	if slices.ContainsFunc(p.NetworkCandidates(), func(c Candidate) bool { return c.URL == cold.URL }) {
		t.Fatal(p)
	}
}

func TestCommunityFallbackRunsBeforeOfficialServerDeadlines(t *testing.T) {
	now := time.Now()
	peer := Candidate{URL: "https://8.8.8.8", Source: Community}
	in := Input{Now: now, NetworkGeneration: "wifi", Community: []Candidate{peer}}
	for i := range MaximumNetworkCandidates {
		node := planNode(i, "global")
		in.Directory.Nodes = append(in.Directory.Nodes, node)
		ep, err := networkendpoint.NormalizeRelay(node.Relay)
		if err != nil {
			t.Fatal(err)
		}
		in.Observations = append(in.Observations, Observation{At: now, NetworkGeneration: "wifi", Identity: ep.IdentityURL, ServerRetryAt: now.Add(time.Minute)})
	}
	plan := selected(t, in)
	if !plan.Decision.CooldownFallback || len(plan.Network) != 1 || plan.Network[0].URL != peer.URL || len(plan.Standby) != MaximumNetworkCandidates {
		t.Fatal(plan)
	}
}

func communityObservation(t *testing.T, input Input, rawURL string) Observation {
	t.Helper()
	ep, err := networkendpoint.NormalizeRelay(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	return Observation{Identity: ep.IdentityURL, At: input.Now, NetworkGeneration: input.NetworkGeneration}
}

func TestCommunityRankingOrdersHistoryAndClampsDuration(t *testing.T) {
	now := time.Now()
	peer := func(host string, verified bool, capacity uint32) Candidate {
		return Candidate{URL: "https://" + host, Source: Community, Verified: verified, CapacityMbps: capacity, ObservedDuration: time.Hour}
	}

	// A recently failed high-capacity peer must rank behind a healthy unmeasured peer,
	// while admitted peers rank first and expose their observation state and clamped duration.
	failed := peer("a-failed.example", true, 10000)
	unmeasured := peer("b-unmeasured.example", true, 25)
	admitted := peer("c-admitted.example", true, 25)
	in := Input{Now: now, NetworkGeneration: "1", Community: []Candidate{failed, unmeasured, admitted}}
	failFact := communityObservation(t, in, failed.URL)
	failFact.Duration = 500 * time.Millisecond
	okFact := communityObservation(t, in, admitted.URL)
	okFact.Admitted = true
	okFact.Duration = 145 * time.Millisecond
	in.Observations = []Observation{failFact, okFact}

	plan := selected(t, in)
	if len(plan.Network) != 2 || plan.Network[0].URL != admitted.URL || plan.Network[1].URL != unmeasured.URL {
		t.Fatalf("community history order = %+v, want [%s, %s]", plan.Network, admitted.URL, unmeasured.URL)
	}
	if d, ok := plan.Network[0].ObservedHandshake(); !ok || d != 145*time.Millisecond || plan.Network[0].HistoryState() != "admitted" {
		t.Fatalf("admitted community candidate = %+v (%v, %t)", plan.Network[0], d, ok)
	}
	if _, ok := plan.Network[1].ObservedHandshake(); ok || plan.Network[1].HistoryState() != "unmeasured" {
		t.Fatalf("unmeasured community candidate exposed handshake: %+v", plan.Network[1])
	}

	// Expired cooldown still leaves Admitted=false within ObservationAge; keep demoted behind unmeasured.
	failFact.CooldownUntil = now.Add(-time.Second)
	failFact.CooldownReason = CooldownServerBackoff
	in.Community = []Candidate{failed, unmeasured}
	in.Observations = []Observation{failFact}
	plan = selected(t, in)
	if len(plan.Network) != 2 || plan.Network[0].URL != unmeasured.URL || plan.Network[1].URL != failed.URL {
		t.Fatalf("expired-cooldown demotion = %+v, want [%s, %s]", plan.Network, unmeasured.URL, failed.URL)
	}
	if _, ok := plan.Network[1].ObservedHandshake(); ok || plan.Network[1].HistoryState() != "failed" {
		t.Fatalf("failed community candidate = %+v", plan.Network[1])
	}

	// Negative duration clamps to bucket 0; same-bucket ties ignore self-reported capacity and use tieBreak, while a faster bucket still wins.
	slow, fast := peer("a-slow.example", true, 0), peer("b-fast.example", true, 10000)
	in = Input{Now: now, NetworkGeneration: "1", Community: []Candidate{slow, fast}}
	slowFact, fastFact := communityObservation(t, in, slow.URL), communityObservation(t, in, fast.URL)
	slowFact.Admitted, fastFact.Admitted = true, true
	for _, tc := range []struct {
		slowDur, fastDur time.Duration
		winner           string
		wantDur          time.Duration
	}{
		{950 * time.Millisecond, 130 * time.Millisecond, fast.URL, 130 * time.Millisecond},
		{90 * time.Millisecond, -time.Second, slow.URL, 90 * time.Millisecond},
		{-time.Second, 90 * time.Millisecond, slow.URL, 0},
	} {
		slowFact.Duration, fastFact.Duration = tc.slowDur, tc.fastDur
		in.Observations = []Observation{slowFact, fastFact}
		got := selected(t, in).Network[0]
		if got.URL != tc.winner {
			t.Fatalf("bucket test %+v picked %s, want %s", tc, got.URL, tc.winner)
		}
		if d, ok := got.ObservedHandshake(); !ok || d != tc.wantDur {
			t.Fatalf("bucket test %+v observed duration = (%v, %t), want (%v, true)", tc, d, ok, tc.wantDur)
		}
	}

	// Verified must remain ahead of history so a single transient failure on the sole verified peer
	// does not let an unverified peer displace the supplemental verified slot.
	verifiedFailed := peer("z-verified.example", true, 0)
	unverified := peer("a-unverified.example", false, 1000)
	in = Input{
		Now:               now,
		NetworkGeneration: "1",
		Directory:         nodedirectory.Payload{Nodes: []nodedirectory.Node{planNode(0, "global"), planNode(1, "cn")}},
		Community:         []Candidate{unverified, verifiedFailed},
		Observations:      []Observation{communityObservation(t, Input{Now: now, NetworkGeneration: "1"}, verifiedFailed.URL)},
	}
	plan = selected(t, in)
	if len(plan.Network) != 3 || plan.Network[2].URL != verifiedFailed.URL || plan.Network[2].HistoryState() != "failed" {
		t.Fatalf("verified supplemental slot = %+v", plan.Network)
	}
}

func TestCommunityColdStartSeedSpreadsAcrossReportedCapacities(t *testing.T) {
	now := time.Now()
	reported := []uint32{0, 1, 25, 10000, ^uint32(0), 0, 0, 5, 0, 50, 0, 0}
	peers := make([]Candidate, 0, len(reported))
	for i, capMbps := range reported {
		peers = append(peers, Candidate{
			URL:          fmt.Sprintf("https://peer%02d.example", i),
			Source:       Community,
			Verified:     true,
			CapacityMbps: capMbps,
		})
	}

	// Empty seed preserves deterministic Identity order without letting capped
	// or inflated peers outrank uncapped (0) defaults.
	base := Input{Now: now, NetworkGeneration: "1", Community: slices.Clone(peers)}
	if got := selected(t, base).Network[0].URL; got != peers[0].URL {
		t.Fatalf("empty seed picked %q, want %q", got, peers[0].URL)
	}

	// Fallback mode: distinct seeds spread selections across peers and ignore input order.
	fallbackVisited := map[string]bool{}
	for i := range 16 {
		in := Input{Now: now, NetworkGeneration: "1", SelectionSeed: fmt.Sprint(i), Community: slices.Clone(peers)}
		plan := selected(t, in)
		slices.Reverse(in.Community)
		if !slices.Equal(plan.Decision.Candidates, selected(t, in).Decision.Candidates) {
			t.Fatalf("fallback tie depended on input order for seed %d", i)
		}
		for _, c := range plan.Network {
			fallbackVisited[c.Identity] = true
		}
	}
	if len(fallbackVisited) <= TargetNetworkRegistrations {
		t.Fatalf("seed failed to spread fallback community picks: %v", fallbackVisited)
	}

	// Supplemental slot alongside healthy official pair also spreads across verified peers.
	supplementalVisited := map[string]bool{}
	dir := nodedirectory.Payload{Nodes: []nodedirectory.Node{planNode(0, "global"), planNode(1, "cn")}}
	for i := range 16 {
		in := Input{Now: now, NetworkGeneration: "1", SelectionSeed: fmt.Sprint(i), Directory: dir, Community: slices.Clone(peers)}
		plan := selected(t, in)
		if len(plan.Network) != 3 || plan.Network[2].Source != Community {
			t.Fatalf("unexpected supplemental plan: %+v", plan.Network)
		}
		supplementalVisited[plan.Network[2].Identity] = true
	}
	if len(supplementalVisited) < 2 {
		t.Fatalf("seed failed to spread supplemental community pick: %v", supplementalVisited)
	}
}

func TestCommunityProbeCooldownDemotionAndSingleNodeFallback(t *testing.T) {
	now := time.Now()
	sybil1 := Candidate{URL: "https://sybil1.example", Source: Community, CapacityMbps: ^uint32(0), CooldownUntil: now.Add(15 * time.Second), ProbeFailed: true}
	sybil2 := Candidate{URL: "https://sybil2.example", Source: Community, CapacityMbps: ^uint32(0), CooldownUntil: now.Add(30 * time.Second), ProbeFailed: true}
	good1 := Candidate{URL: "https://good1.example", Source: Community}
	good2 := Candidate{URL: "https://good2.example", Source: Community, CapacityMbps: 25}

	// Active probe cooldown filters broken/Sybil high-capacity peers and surfaces healthy peers.
	plan := selected(t, Input{Now: now, NetworkGeneration: "1", Community: []Candidate{sybil1, sybil2, good1, good2}})
	if plan.Decision.CooldownFallback || len(plan.Network) != 2 || plan.Network[0].URL != good1.URL || plan.Network[1].URL != good2.URL {
		t.Fatalf("cooled sybils displaced healthy peers: %+v", plan)
	}
	if len(plan.Decision.Filters) != 2 || plan.Decision.Filters[0].Reason != "community_cooldown" || plan.Decision.Filters[1].Reason != "community_cooldown" {
		t.Fatalf("expected community_cooldown filters, got %+v", plan.Decision.Filters)
	}

	// After CooldownUntil expires, ProbeFailed keeps the high-capacity peer behind unmeasured peers
	// and reports HistoryState() == "failed".
	expired := sybil1
	expired.CooldownUntil = now.Add(-time.Second)
	plan = selected(t, Input{Now: now, NetworkGeneration: "1", Community: []Candidate{expired, good1, good2}})
	if len(plan.Network) != 2 || plan.Network[0].URL != good1.URL || plan.Network[1].URL != good2.URL || len(plan.Decision.Filters) != 0 {
		t.Fatalf("expired-cooldown ProbeFailed peer jumped ahead of unmeasured peers: %+v", plan)
	}
	plan = selected(t, Input{Now: now, NetworkGeneration: "1", Community: []Candidate{expired, good1}})
	if len(plan.Network) != 2 || plan.Network[0].URL != good1.URL || plan.Network[1].URL != expired.URL || plan.Network[1].HistoryState() != "failed" {
		t.Fatalf("ProbeFailed history projection = %+v", plan.Network)
	}

	// When NO configured, official, or uncooled community route exists, fall back to the
	// earliest-expiring cooled community peer instead of returning an empty plan.
	ipCooled := Candidate{URL: "https://1.1.1.1", Source: Community, CooldownUntil: now.Add(5 * time.Second), ProbeFailed: true}
	plan = selected(t, Input{Now: now, NetworkGeneration: "1", Community: []Candidate{sybil2, sybil1, ipCooled}})
	if !plan.Decision.CooldownFallback || len(plan.Decision.Filters) != 0 ||
		len(plan.Network) != 2 || plan.Network[0].URL != sybil1.URL || plan.Network[1].URL != sybil2.URL ||
		len(plan.Standby) != 1 || plan.Standby[0].URL != ipCooled.URL {
		t.Fatalf("sole cooled community fallback = %+v", plan)
	}

	// Configured routes keep their own registration lifetimes.
	plan = selected(t, Input{Now: now, NetworkGeneration: "1", Configured: []string{"https://own.example"}, Community: []Candidate{sybil1}})
	if plan.Decision.CooldownFallback || len(plan.Network) != 0 || len(plan.Decision.Filters) != 1 || plan.Decision.Filters[0].Reason != "community_cooldown" {
		t.Fatalf("configured plan unexpectedly fell back to cooled community peer: %+v", plan)
	}
}

func TestCommunityObservationCooldownFallbackPrioritizesDialableAndServerDeadlines(t *testing.T) {
	now := time.Now()
	peer := func(host string) Candidate {
		return Candidate{URL: "https://" + host, Source: Community}
	}
	obs := func(in Input, rawURL string, reason CooldownReason, local, server time.Duration) Observation {
		fact := communityObservation(t, in, rawURL)
		fact.CooldownReason = reason
		if local > 0 {
			fact.CooldownUntil = now.Add(local)
		}
		if server > 0 {
			fact.ServerRetryAt = now.Add(server)
		}
		return fact
	}

	// Soft-cooled observations activate CooldownFallback when official relays are
	// absent, ranking transport failures ahead of node rejections and keeping
	// DNS names ahead of IP literals within the immediately dialable tier.
	rejectedNamed := peer("a-rejected.example")
	laterNamed := peer("b-later.example")
	earlierNamed := peer("c-earlier.example")
	softIP := peer("1.1.1.1")
	in := Input{Now: now, NetworkGeneration: "1", Community: []Candidate{rejectedNamed, laterNamed, earlierNamed, softIP}}
	in.Observations = []Observation{
		obs(in, rejectedNamed.URL, CooldownNodeRejected, 5*time.Second, 0),
		obs(in, laterNamed.URL, CooldownTransportFailure, 30*time.Second, 0),
		obs(in, earlierNamed.URL, CooldownTransportFailure, 15*time.Second, 0),
		obs(in, softIP.URL, CooldownTransportFailure, 5*time.Second, 0),
	}
	plan := selected(t, in)
	if !plan.Decision.CooldownFallback || len(plan.Decision.Filters) != 0 ||
		len(plan.Network) != 2 || plan.Network[0].URL != earlierNamed.URL || plan.Network[1].URL != laterNamed.URL ||
		len(plan.Standby) != 1 || plan.Standby[0].URL != softIP.URL {
		t.Fatalf("soft-cooled observation fallback = %+v", plan)
	}

	// A server-backed-off named peer must not stall an immediately dialable
	// soft-cooled IP-literal peer in Standby.
	hardNamed := peer("hard.example")
	in = Input{Now: now, NetworkGeneration: "1", Community: []Candidate{hardNamed, softIP}}
	in.Observations = []Observation{
		obs(in, hardNamed.URL, CooldownServerBackoff, 15*time.Second, time.Minute),
		obs(in, softIP.URL, CooldownTransportFailure, 20*time.Second, 0),
	}
	plan = selected(t, in)
	if !plan.Decision.CooldownFallback || len(plan.Decision.Filters) != 0 ||
		len(plan.Network) != 1 || plan.Network[0].URL != softIP.URL || !plan.Network[0].ServerRetryAt.IsZero() ||
		len(plan.Standby) != 1 || plan.Standby[0].URL != hardNamed.URL || !plan.Standby[0].ServerRetryAt.Equal(now.Add(time.Minute)) {
		t.Fatalf("hard named displaced dialable soft IP = %+v", plan)
	}

	// Mixed soft named, hard named, and soft IP must keep the hard named peer out
	// of the initial dialable wave so soft IP is not blocked by a sleeping peer.
	in = Input{Now: now, NetworkGeneration: "1", Community: []Candidate{earlierNamed, hardNamed, softIP}}
	in.Observations = []Observation{
		obs(in, earlierNamed.URL, CooldownTransportFailure, 15*time.Second, 0),
		obs(in, hardNamed.URL, CooldownServerBackoff, 15*time.Second, time.Minute),
		obs(in, softIP.URL, CooldownTransportFailure, 20*time.Second, 0),
	}
	plan = selected(t, in)
	if !plan.Decision.CooldownFallback ||
		len(plan.Network) != 1 || plan.Network[0].URL != earlierNamed.URL ||
		len(plan.Standby) != 2 || plan.Standby[0].URL != softIP.URL || plan.Standby[1].URL != hardNamed.URL {
		t.Fatalf("mixed soft/hard community waves = %+v", plan)
	}

	// When every community peer carries ServerRetryAt, pick earliest-expiring
	// deadlines first and break equal deadlines in favor of DNS names.
	hardIPSoon := peer("8.8.8.8")
	hardNamedSame := peer("same.example")
	in = Input{Now: now, NetworkGeneration: "1", Community: []Candidate{hardNamed, hardIPSoon}}
	in.Observations = []Observation{
		obs(in, hardNamed.URL, CooldownServerBackoff, 15*time.Second, time.Minute),
		obs(in, hardIPSoon.URL, CooldownServerBackoff, 15*time.Second, 10*time.Second),
	}
	plan = selected(t, in)
	if !plan.Decision.CooldownFallback || len(plan.Standby) != 0 ||
		len(plan.Network) != 2 || plan.Network[0].URL != hardIPSoon.URL || plan.Network[1].URL != hardNamed.URL ||
		!plan.Network[0].ServerRetryAt.Equal(now.Add(10*time.Second)) {
		t.Fatalf("all-hard server deadline order = %+v", plan)
	}

	in.Community = []Candidate{hardIPSoon, hardNamedSame, hardNamed}
	in.Observations = append(in.Observations, obs(in, hardNamedSame.URL, CooldownServerBackoff, 15*time.Second, 10*time.Second))
	plan = selected(t, in)
	if !plan.Decision.CooldownFallback || len(plan.Standby) != 0 ||
		len(plan.Network) != 2 || plan.Network[0].URL != hardNamedSame.URL || plan.Network[1].URL != hardIPSoon.URL {
		t.Fatalf("equal server deadline DNS tie-break = %+v", plan)
	}

	// A dialable official relay still keeps cooled community peers filtered.
	in = Input{
		Now:               now,
		NetworkGeneration: "1",
		Directory:         nodedirectory.Payload{Nodes: []nodedirectory.Node{planNode(0, "global")}},
		Community:         []Candidate{earlierNamed},
	}
	in.Observations = []Observation{obs(in, earlierNamed.URL, CooldownTransportFailure, 15*time.Second, 0)}
	plan = selected(t, in)
	if plan.Decision.CooldownFallback || len(plan.Network) != 1 || plan.Network[0].Source != Official ||
		len(plan.Decision.Filters) != 1 || plan.Decision.Filters[0].Reason != "community_cooldown" {
		t.Fatalf("official plan unexpectedly included cooled community peer = %+v", plan)
	}
}

func TestThrottledConfiguredRouteAllowsVerifiedCommunityFallback(t *testing.T) {
	own := "https://own.example"
	warm := Candidate{URL: "https://peer.example", Source: Community, Verified: true}
	cold := Candidate{URL: "https://cold.example", Source: Community}
	in := Input{Now: time.Now(), Configured: []string{own}, Community: []Candidate{cold, warm}}
	for _, address := range []string{own, warm.URL, cold.URL} {
		fact := communityObservation(t, in, address)
		fact.ServerRetryAt = in.Now.Add(time.Minute)
		in.Observations = append(in.Observations, fact)
	}
	in.Observations[0].ServerRetryAt = in.Now.Add(time.Hour)
	if plan := selected(t, in); !slices.Equal(plan.Decision.Candidates, []string{own, warm.URL}) || len(plan.Standby) != 0 {
		t.Fatalf("automatic mode lost a verified peer or expanded cold probes: %+v", plan)
	}
	in.Policy.ConfiguredOnly = true
	if plan := selected(t, in); !slices.Equal(plan.Decision.Candidates, []string{own}) || len(plan.NetworkCandidates()) != 0 {
		t.Fatalf("explicit selection changed: %+v", plan)
	}
}

func TestSoftFallbackPreservesEarliestDeadlineOutsideLastSlot(t *testing.T) {
	in := Input{Now: time.Now()}
	observe := func(url string, delay time.Duration) {
		fact := communityObservation(t, in, url)
		fact.CooldownUntil = in.Now.Add(time.Minute)
		if delay > 0 {
			fact.ServerRetryAt = in.Now.Add(delay)
		}
		in.Observations = append(in.Observations, fact)
	}
	for i := range MaximumEndpoints - 1 {
		url := fmt.Sprintf("https://own%d.example", i)
		in.Configured = append(in.Configured, url)
		observe(url, time.Minute)
	}
	limited, soft := planNode(0, "global"), planNode(1, "cn")
	in.Directory.Nodes = []nodedirectory.Node{limited, soft}
	observe(limited.Relay, 3*time.Second)
	observe(soft.Relay, 0)
	check := func(first, retry string) {
		t.Helper()
		p := selected(t, in)
		if len(p.Network) != 1 || p.Network[0].URL != first || len(p.Standby) != 1 || p.Standby[0].URL != retry {
			t.Fatalf("network=%v standby=%v, want %s before %s", p.Network, p.Standby, first, retry)
		}
	}
	check(soft.Relay, limited.Relay)
	in.Directory.Nodes = in.Directory.Nodes[:1]
	peer := Candidate{URL: "https://warm.example", Source: Community, Verified: true}
	in.Community = []Candidate{peer}
	observe(peer.URL, 0)
	check(peer.URL, limited.Relay)
	earlier := Candidate{URL: "https://early.example", Source: Community, Verified: true}
	in.Community = append(in.Community, earlier)
	observe(earlier.URL, time.Second)
	check(peer.URL, earlier.URL)
}

func TestRetryReserveSharesTheStandbyBudget(t *testing.T) {
	in := Input{Now: time.Now(), NetworkGeneration: "wifi"}
	for i := range 8 {
		node := planNode(i, "global")
		in.Directory.Nodes = append(in.Directory.Nodes, node)
		if i >= TargetNetworkRegistrations+1 {
			fact := observed(t, in, node)
			fact.ServerRetryAt = in.Now.Add(time.Duration(i) * time.Minute)
			in.Observations = append(in.Observations, fact)
		}
	}
	for i := range 5 {
		c := Candidate{URL: fmt.Sprintf("https://peer%d.example", i), Source: Community, Verified: i != 0}
		in.Community = append(in.Community, c)
		fact := communityObservation(t, in, c.URL)
		fact.ServerRetryAt = in.Now.Add(time.Duration(i+1) * time.Second)
		in.Observations = append(in.Observations, fact)
	}
	for range 2 {
		p := selected(t, in)
		if len(p.Network) != TargetNetworkRegistrations || len(p.Standby) != MaximumNetworkCandidates ||
			!p.Standby[0].ServerRetryAt.IsZero() || p.Standby[1].URL != "https://peer1.example" ||
			p.Standby[2].URL != "https://peer2.example" || !p.Standby[3].ServerRetryAt.Equal(in.Now.Add(3*time.Minute)) {
			t.Fatalf("unexpected bounded retry reserve: %+v", p.Standby)
		}
		slices.Reverse(in.Directory.Nodes)
		slices.Reverse(in.Community)
	}
}

func TestMixedRetryWavePreservesIndependentDeadlinesAndBudgets(t *testing.T) {
	in := Input{Now: time.Now(), NetworkGeneration: "wifi"}
	for i, delay := range []time.Duration{time.Minute, 10 * time.Second, time.Hour, 30 * time.Second} {
		node := planNode(i, "global")
		in.Directory.Nodes = append(in.Directory.Nodes, node)
		fact := observed(t, in, node)
		fact.ServerRetryAt = in.Now.Add(delay)
		in.Observations = append(in.Observations, fact)
	}
	for i, delay := range []time.Duration{time.Second, 30 * time.Second, 20 * time.Second, 25 * time.Second} {
		c := Candidate{URL: fmt.Sprintf("https://peer%d.example", i), Source: Community, Verified: i != 0}
		in.Community = append(in.Community, c)
		fact := communityObservation(t, in, c.URL)
		fact.ServerRetryAt = in.Now.Add(delay)
		in.Observations = append(in.Observations, fact)
	}
	plan := selected(t, in)
	// The cold peer cannot consume a new probe. Two verified peers can use
	// the community wave, leaving room for the two earliest directory routes.
	nodes := in.Directory.Nodes
	want := []string{nodes[1].Relay, in.Community[2].URL, in.Community[3].URL, nodes[3].Relay}
	if !plan.Decision.CooldownFallback || !slices.Equal(plan.Decision.Candidates, want) || len(plan.Standby) != 0 {
		t.Fatalf("mixed retries = %+v, want %v", plan, want)
	}
	if len(plan.UncooledCommunityCandidates()) != 0 || !slices.Contains(plan.Decision.Filters, Filter{in.Community[0].URL, "community_cooldown"}) {
		t.Fatalf("sleeping peers leaked into discovery or cold probe budget: %+v", plan)
	}
	// Even in fallback a locally cooled official can dial before any server deadline.
	in.Observations[0].ServerRetryAt = time.Time{}
	in.Observations[0].CooldownUntil = in.Now.Add(time.Minute)
	plan = selected(t, in)
	if plan.Network[0].URL != nodes[0].Relay || len(plan.DirectoryCandidates()) != len(plan.Network) ||
		len(plan.Standby) != TargetNetworkRegistrations || plan.Standby[0].URL != in.Community[2].URL || plan.Standby[1].URL != in.Community[3].URL {
		t.Fatalf("dialable official displaced by a server retry: %+v", plan)
	}
}
