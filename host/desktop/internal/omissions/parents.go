package omissions

import (
	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/engine"
)

func parentHint(item engine.ShareSourceIssue, ranked []engine.ShareSourceIssue) string {
	parents := item.Parents
	root := parents.Depth() - 1
	// Compare the visible pair first. A retained but hidden match can still
	// make a bare name misleading when the sender looks for the skipped item.
	for _, other := range ranked {
		if item.Directory == other.Directory || !item.SharesDisplayName(other.SourceOmission) {
			continue
		}
		distance, found := distinguishingAncestor(parents, other.Parents)
		if !found {
			return compactParents(parents, root)
		}
		if item.Reason.IsPathLimit() {
			// Keep the nearest two directories for re-sharing. Replace the
			// root only when the distinction would otherwise be elided.
			if distance < 2 {
				distance = root
			}
			return compactParents(parents, distance)
		}
		if distance > 1 {
			return parents.Ancestor(distance) + "/…"
		}
		return compactParents(parents, distance)
	}
	if item.Reason.IsPathLimit() {
		return compactParents(parents, root)
	}
	return ""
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

func compactParents(parents catalog.OmissionParents, distance int) string {
	first := parents.Ancestor(distance)
	switch {
	case distance <= 0:
		return first
	case distance == 1:
		return first + "/" + parents.Ancestor(0)
	case distance == 2:
		return first + "/" + parents.Ancestor(1) + "/" + parents.Ancestor(0)
	default:
		return first + "/…/" + parents.Ancestor(1) + "/" + parents.Ancestor(0)
	}
}
