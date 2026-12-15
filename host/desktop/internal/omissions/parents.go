package omissions

import (
	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/engine"
)

func parentHint(item engine.ShareSourceIssue, ranked []engine.ShareSourceIssue) string {
	parents := item.Parents
	root := parents.Depth() - 1
	// Several examples may share the same leaf. A branch that distinguishes
	// two teams may still need a nearer directory to distinguish their months.
	nearest, farthest := root, -1
	var matched bool
	var suffixDepth int
	for _, other := range ranked {
		if item.Directory == other.Directory || !item.SharesDisplayName(other.SourceOmission) {
			continue
		}
		matched = true
		if distance, found := distinguishingAncestor(parents, other.Parents); found {
			nearest, farthest = min(nearest, distance), max(farthest, distance)
		} else if depth := other.Parents.Depth(); parents.Ancestor(depth) != "" {
			// Only the longer path can show a level above a shared suffix.
			suffixDepth = max(suffixDepth, depth)
		}
	}
	if !matched && !item.Reason.IsPathLimit() {
		return ""
	}
	if farthest < 0 {
		return compactParents(parents, root, 0)
	}
	if item.Reason.IsPathLimit() {
		// Keep the nearest two directories for re-sharing.
		nearest = 0
		if farthest < 2 {
			farthest = root
		}
	} else if nearest == 1 {
		// Keep the immediate parent when only one trailing level would be elided.
		nearest = 0
	}
	// Beyond the two trailing labels, compactParents has space for one
	// ancestor. A known branch takes precedence over extending a suffix.
	if farthest <= nearest+1 {
		farthest = max(farthest, suffixDepth)
	}
	return compactParents(parents, farthest, nearest)
}

func distinguishingAncestor(parents, other catalog.OmissionParents) (int, bool) {
	for distance := range min(parents.Depth(), other.Depth()) {
		name, peer := parents.Ancestor(distance), other.Ancestor(distance)
		if name != "" && peer != "" && name != peer {
			return distance, true
		}
	}
	return 0, false
}

func compactParents(parents catalog.OmissionParents, farthest, nearest int) string {
	first, last := parents.Ancestor(farthest), parents.Ancestor(nearest)
	if first == "" {
		return ""
	}
	if nearest > 0 {
		last += "/…"
	}
	switch farthest - nearest {
	case 0:
		return last
	case 1:
		return first + "/" + last
	}
	// Only the ends of very deep paths survive in the snapshot.
	middle := parents.Ancestor(nearest + 1)
	if middle == "" {
		return first + "/…/" + last
	}
	if farthest == nearest+2 {
		return first + "/" + middle + "/" + last
	}
	return first + "/…/" + middle + "/" + last
}
