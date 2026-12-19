// Package omissions projects share-wide source feedback for the desktop.
package omissions

import (
	"cmp"
	"maps"
	"slices"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/engine"
)

type Example struct {
	Name             string                       `json:"name"`
	ParentHint       string                       `json:"parent_hint,omitempty"`
	Reason           catalog.SourceOmissionReason `json:"reason"`
	ConflictingNames []string                     `json:"conflicting_names,omitempty"`
	MemberCount      uint64                       `json:"member_count,omitempty"`
	ConflictKind     catalog.SiblingConflictKind  `json:"conflict_kind,omitempty"`
}

type Summary struct {
	Count        uint64                       `json:"count"`
	ReasonCounts catalog.SourceOmissionCounts `json:"reason_counts"`
	// RemainingCount excludes every entry covered by an example, including whole conflict groups.
	RemainingCount uint64    `json:"remaining_count"`
	Examples       []Example `json:"examples,omitempty"`
}

func Project(source *engine.ShareSourceOmissions) *Summary {
	if source == nil || source.Count == 0 {
		return nil
	}
	result := &Summary{
		Count: source.Count, RemainingCount: source.Count,
		ReasonCounts: make(catalog.SourceOmissionCounts, len(source.ReasonCounts)),
		Examples:     make([]Example, 0, len(source.Issues)),
	}
	maps.Copy(result.ReasonCounts, source.ReasonCounts)
	ranked := rankIssues(source.Issues)
	// Engine already bounds independent issues per reason. Only the card limits
	// the ranked list further, so details can still identify every retained repair.
	for _, item := range ranked {
		example := Example{Name: item.Name, Reason: item.Reason, ParentHint: parentHint(item, ranked)}
		if item.Reason == catalog.SourceOmissionNameCollision {
			// Details show at most three spellings, regardless of the group's size.
			const maxOtherNames = 2
			others := item.ConflictingNames()
			example.ConflictingNames = others[:min(len(others), maxOtherNames)]
			example.MemberCount = item.EntryCount()
			example.ConflictKind = item.ConflictKind()
		}
		result.Examples = append(result.Examples, example)
		result.RemainingCount -= min(result.RemainingCount, item.EntryCount())
	}
	return result
}

// A single denied or overlong directory can hide an entire subtree.
// Counts describe scale independently, so changing them never displaces
// an equally actionable repair the sender may already be reading.
type priority uint8

const (
	access priority = iota
	path
	rename
	download
	incidental
)

func repairPriority(reason catalog.SourceOmissionReason) priority {
	switch {
	case reason == catalog.SourceOmissionAccessDenied:
		return access
	case reason.IsPathLimit():
		return path
	case reason == catalog.SourceOmissionNameCollision, reason == catalog.SourceOmissionName:
		return rename
	case reason == catalog.SourceOmissionCloudPlaceholder:
		return download
	default:
		return incidental
	}
}

func rankIssues(issues []engine.ShareSourceIssue) []engine.ShareSourceIssue {
	if len(issues) < 2 {
		return issues
	}
	ranked := slices.Clone(issues)
	slices.SortStableFunc(ranked, func(a, b engine.ShareSourceIssue) int {
		return cmp.Compare(repairPriority(a.Reason), repairPriority(b.Reason))
	})
	return ranked
}
