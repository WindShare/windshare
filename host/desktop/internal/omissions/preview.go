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
	Count          uint64                       `json:"count"`
	ReasonCounts   catalog.SourceOmissionCounts `json:"reason_counts"`
	RemainingCount uint64                       `json:"remaining_count"`
	Preview        []Example                    `json:"preview,omitempty"`
}

func Project(source *engine.ShareSourceOmissions) *Summary {
	if source == nil || source.Count == 0 {
		return nil
	}
	result := &Summary{
		Count: source.Count, RemainingCount: source.Count,
		ReasonCounts: make(catalog.SourceOmissionCounts, len(source.ReasonCounts)),
	}
	maps.Copy(result.ReasonCounts, source.ReasonCounts)
	for _, item := range selectIssues(source.Issues) {
		example := Example{Name: item.Name, Reason: item.Reason}
		if item.Reason == catalog.SourceOmissionNameCollision {
			// Three spellings fit the short preview. Wider groups still report their full size.
			const maxOtherNames = 2
			others := item.ConflictingNames()
			example.ConflictingNames = others[:min(len(others), maxOtherNames)]
			example.MemberCount = item.EntryCount()
			example.ConflictKind = item.ConflictKind()
		}
		if item.Reason.IsPathLimit() || ambiguousName(item, source.Issues) {
			example.ParentHint = item.ParentHint
		}
		result.Preview = append(result.Preview, example)
		result.RemainingCount -= min(result.RemainingCount, item.EntryCount())
	}
	return result
}

const previewLimit = 2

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

func selectIssues(issues []engine.ShareSourceIssue) []engine.ShareSourceIssue {
	if len(issues) < 2 {
		return issues
	}
	ranked := slices.Clone(issues)
	slices.SortStableFunc(ranked, func(a, b engine.ShareSourceIssue) int {
		return cmp.Compare(repairPriority(a.Reason), repairPriority(b.Reason))
	})
	return ranked[:min(len(ranked), previewLimit)]
}

func ambiguousName(item engine.ShareSourceIssue, issues []engine.ShareSourceIssue) bool {
	return slices.ContainsFunc(issues, func(other engine.ShareSourceIssue) bool {
		return item.Directory != other.Directory && item.SharesSpelling(other.SourceOmission)
	})
}
