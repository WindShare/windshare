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
	for _, other := range ranked {
		if item.Directory == other.Directory || !item.SharesDisplayName(other.SourceOmission) {
			continue
		}
		distance, found := distinguishingAncestor(parents, other.Parents)
		if !found {
			return compactParents(parents, root, 0)
		}
		nearest, farthest = min(nearest, distance), max(farthest, distance)
	}
	if item.Reason.IsPathLimit() {
		// Keep the nearest two directories for re-sharing.
		if farthest < 2 {
			farthest = root
		}
		return compactParents(parents, farthest, 0)
	}
	if farthest < 0 {
		return ""
	}
	// Keep the immediate parent when only one trailing level would be elided.
	if nearest == 1 {
		nearest = 0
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
