package relayplan

import (
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/windshare/windshare/core/nodedirectory"
)

func TestColdStartWeightsEachZoneWithoutChangingCoverage(t *testing.T) {
	large, small := planNode(0, "global"), planNode(1, "global")
	large.CapacityMbps, small.CapacityMbps = 300, 100
	large.Region, small.Region = "eu", "us"
	mainland := planNode(2, "cn")
	mainland.CapacityMbps = 200
	input := Input{NetworkGeneration: "1", Directory: nodedirectory.Payload{
		Nodes: []nodedirectory.Node{large, mainland, small},
	}}
	if plan := selected(t, input); plan.Network[0].Alias != large.Alias || plan.Standby[0].Alias != small.Alias {
		t.Fatalf("empty seed changed capacity order: %+v", plan)
	}
	// The mainland node falls between the two global capacities. Replacing
	// pairwise comparisons within one zone would create a comparison cycle.
	const samples = 1024
	var largeFirst int
	for i := range samples {
		input.SelectionSeed = strconv.Itoa(i)
		plan := selected(t, input)
		if len(plan.Network) != 2 || plan.Network[0].Zone != "global" || plan.Network[1].Alias != mainland.Alias ||
			len(plan.Standby) != 1 || plan.Standby[0].Zone != "global" || plan.Standby[0].Alias == plan.Network[0].Alias {
			t.Fatalf("seed %d lost a zone or alternate: %+v", i, plan)
		}
		if plan.Network[0].Alias == large.Alias {
			largeFirst++
		}
		if i < 24 {
			slices.Reverse(input.Directory.Nodes)
			if !slices.Equal(plan.NetworkCandidates(), selected(t, input).NetworkCandidates()) {
				t.Fatalf("seed %d depended on directory order", i)
			}
			pair := input
			pair.Policy.GlobalPairCoversMainland = true
			if got := selected(t, pair); got.Network[0] != plan.Network[0] || got.Network[1] != plan.Standby[0] {
				t.Fatalf("seed %d lost global pair coverage: %+v", i, got)
			}
		}
	}
	if fraction := float64(largeFirst) / samples; fraction < 0.70 || fraction > 0.80 {
		t.Fatalf("300:100 capacity split yielded %d/%d first choices", largeFirst, samples)
	}
}

func TestColdStartOrderSurvivesBackupArbitrationAndStandby(t *testing.T) {
	primary := planNode(0, "cn")
	primary.CapacityMbps = 500
	a, b, c := planNode(1, "global"), planNode(2, "global"), planNode(3, "global")
	a.CapacityMbps, b.CapacityMbps, c.CapacityMbps = 300, 200, 100
	input := Input{NetworkGeneration: "1", Directory: nodedirectory.Payload{
		Nodes: []nodedirectory.Node{primary, a, b, c},
	}}
	visited := make(map[string]bool)
	for i := range 64 {
		input.SelectionSeed = strconv.Itoa(i)
		plan := selected(t, input)
		if plan.Network[0].Alias != primary.Alias || len(plan.Standby) != 2 {
			t.Fatalf("seed %d unexpected startup waves: %+v", i, plan)
		}
		backup := plan.Network[1]
		visited[backup.Alias] = true
		// Admission may see a different primary or a subset of the original
		// contenders. Its winner must still follow the frozen plan's order.
		options := []Candidate{plan.Standby[1], plan.Standby[0], backup}
		if got := BackupIndex(plan.Network[0], options, plan.Policy); got != 2 {
			t.Fatalf("seed %d selected %s over %s", i, options[got].Alias, backup.Alias)
		}
		options[2] = backup.WithRegistrationFailure()
		if got := BackupIndex(plan.Network[0], options, plan.Policy); got != 1 {
			t.Fatalf("seed %d skipped first healthy standby: %v", i, options)
		}
		slices.Reverse(input.Directory.Nodes)
		if !slices.Equal(plan.NetworkCandidates(), selected(t, input).NetworkCandidates()) {
			t.Fatalf("seed %d changed standby order", i)
		}
	}
	if len(visited) != 3 {
		t.Fatalf("backup never spread across all peers: %v", visited)
	}
}

func TestColdStartPreservesMeasuredAndDeferredPriorities(t *testing.T) {
	now := time.Unix(100, 0)
	input := Input{Now: now, NetworkGeneration: "1"}
	for i := range 7 {
		n := planNode(i, "global")
		n.CapacityMbps = uint32(100 + 100*i)
		input.Directory.Nodes = append(input.Directory.Nodes, n)
	}
	nodes := input.Directory.Nodes
	nodes[2].CapacityMbps = BulkCapacityThresholdMbps - 1
	nodes[4].Status = nodedirectory.Canary
	input.Observations = []Observation{observed(t, input, nodes[0]), observed(t, input, nodes[1]),
		observed(t, input, nodes[5]), observed(t, input, nodes[6])}
	input.Observations[0].Admitted = true
	input.Observations[1].Admitted = true
	input.Observations[1].Duration = 2 * DurationBucket
	input.Observations[2].CooldownReason = CooldownNodeRejected
	input.Observations[2].CooldownUntil = now.Add(time.Minute)
	input.Observations[3].ServerRetryAt = now.Add(time.Minute)
	for i := range 16 {
		input.SelectionSeed = strconv.Itoa(i)
		p := selected(t, input)
		if p.Network[0].Alias != nodes[0].Alias || p.Network[1].Alias != nodes[1].Alias ||
			len(p.Standby) != 4 || p.Standby[0].Alias != nodes[3].Alias || p.Standby[1].Alias != nodes[2].Alias ||
			!p.Standby[2].Canary || p.Standby[3].Alias != nodes[6].Alias || len(p.Decision.Filters) != 1 {
			t.Fatalf("seed %d displaced a higher priority: %+v", i, p)
		}
	}
}
