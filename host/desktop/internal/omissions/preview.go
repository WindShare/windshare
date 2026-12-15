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
	for _, item := range selectExamples(source) {
		example := Example{Name: item.Name, Reason: item.Reason}
		if item.Reason == catalog.SourceOmissionNameCollision {
			// Three spellings fit the short preview. Wider groups still report their full size.
			const maxOtherNames = 2
			others := item.ConflictingNames()
			example.ConflictingNames = others[:min(len(others), maxOtherNames)]
			example.MemberCount = item.EntryCount()
			example.ConflictKind = item.ConflictKind()
		}
		if item.Reason.IsPathLimit() || ambiguousName(item, source.Examples) {
			example.ParentHint = item.ParentHint
		}
		result.Preview = append(result.Preview, example)
		result.RemainingCount -= min(result.RemainingCount, item.EntryCount())
	}
	return result
}

// A single denied or overlong directory can exclude an entire subtree.
var priority = [...]catalog.SourceOmissionReason{
	catalog.SourceOmissionAccessDenied,
	catalog.SourceOmissionPathTooDeep,
	catalog.SourceOmissionPathTooLong,
	catalog.SourceOmissionNativePathTooLong,
	catalog.SourceOmissionNameCollision,
	catalog.SourceOmissionCloudPlaceholder,
	catalog.SourceOmissionName,
	catalog.SourceOmissionReparsePoint,
	catalog.SourceOmissionSymbolicLink,
	catalog.SourceOmissionSpecialFile,
}

func rank(reason catalog.SourceOmissionReason) int {
	if index := slices.Index(priority[:], reason); index >= 0 {
		return index
	}
	return len(priority)
}

// The first slot gives the most actionable repair. Reserve a path example
// for the shorter-path suggestion, then favor widespread actionable causes
// over incidental links and repeats. Ties keep discovery order.
func selectExamples(source *engine.ShareSourceOmissions) []engine.ShareSourceOmissionExample {
	items := source.Examples
	if len(items) < 2 {
		return items
	}
	// Catalog emits each group once. Only the selected sample itself is ineligible.
	first := &items[0]
	for i := range items {
		if rank(items[i].Reason) < rank(first.Reason) {
			first = &items[i]
		}
	}
	selected := []engine.ShareSourceOmissionExample{*first}
	var second *engine.ShareSourceOmissionExample
	for i := range items {
		item := &items[i]
		if item == first {
			continue
		}
		if second == nil || preferSecond(first.Reason, item.Reason, second.Reason, source.ReasonCounts) {
			second = item
		}
	}
	if second != nil {
		selected = append(selected, *second)
	}
	return selected
}

type previewGroup uint8

const (
	pathRepair previewGroup = iota
	actionable
	incidental
	repeat
)

func secondGroup(first, next catalog.SourceOmissionReason) previewGroup {
	switch {
	case next == first:
		return repeat
	case next.IsPathLimit():
		if first.IsPathLimit() {
			return repeat
		}
		return pathRepair
	case next == catalog.SourceOmissionNameCollision, next == catalog.SourceOmissionCloudPlaceholder,
		next == catalog.SourceOmissionName, next == catalog.SourceOmissionAccessDenied:
		return actionable
	default:
		return incidental
	}
}

func preferSecond(first, candidate, previous catalog.SourceOmissionReason, counts catalog.SourceOmissionCounts) bool {
	return cmp.Or(
		cmp.Compare(secondGroup(first, candidate), secondGroup(first, previous)),
		cmp.Compare(counts[previous], counts[candidate]),
		cmp.Compare(rank(candidate), rank(previous)),
	) < 0
}

func ambiguousName(item engine.ShareSourceOmissionExample, examples []engine.ShareSourceOmissionExample) bool {
	return slices.ContainsFunc(examples, func(other engine.ShareSourceOmissionExample) bool {
		return item.Directory != other.Directory && item.SharesSpelling(other.SourceOmission)
	})
}
