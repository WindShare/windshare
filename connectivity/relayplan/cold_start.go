package relayplan

import (
	"cmp"
	"crypto/sha256"
	"encoding/binary"
	"math"
	"slices"
)

type coldPool struct {
	zone   string
	canary bool
	bulk   bool
}

// Preserve the zone of every slot in the existing priority order. Mixing
// weighted comparisons within a zone with capacity comparisons across zones
// would make the sort non-transitive.
func (o selectionOrder) spreadColdStarts(ready []Candidate) {
	if o.coldPrefix == "" || len(ready) < 2 {
		return
	}
	pools := make(map[coldPool][]int)
	for i, c := range ready {
		if c.history != unmeasured || c.CapacityMbps == 0 {
			continue
		}
		pool := coldPool{zone: c.Zone, canary: c.Canary, bulk: c.CapacityMbps >= BulkCapacityThresholdMbps}
		pools[pool] = append(pools[pool], i)
	}
	for _, slots := range pools {
		if len(slots) > 1 {
			o.rankPool(ready, slots)
		}
	}
}

func (o selectionOrder) rankPool(ready []Candidate, slots []int) {
	type draw struct {
		candidate Candidate
		cost      float64
	}
	draws := make([]draw, len(slots))
	for i, slot := range slots {
		c := ready[slot]
		draws[i] = draw{candidate: c, cost: o.coldCost(c)}
	}
	// Equal draws retain the deterministic capacity and identity tie-break.
	slices.SortStableFunc(draws, func(a, b draw) int { return cmp.Compare(a.cost, b.cost) })
	for i, slot := range slots {
		ready[slot] = draws[i].candidate
	}
}

func (o selectionOrder) coldCost(c Candidate) float64 {
	// Independent exponential draws give each endpoint a first-choice
	// probability proportional to its capacity, including after a removal.
	// Midpoints of 52-bit bins are exactly representable and exclude 0 and 1.
	const bits = 52
	digest := sha256.Sum256([]byte(o.coldPrefix + c.Identity))
	bin := binary.BigEndian.Uint64(digest[:]) >> (64 - bits)
	u := (float64(bin) + 0.5) / (1 << bits)
	return -math.Log(u) / float64(c.CapacityMbps)
}
