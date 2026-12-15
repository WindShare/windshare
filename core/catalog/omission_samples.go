package catalog

import (
	"cmp"
	"slices"
)

// DirectoryOmissionSamples keeps native evidence attached to its item as the
// sample changes, without requiring catalog to understand platform metadata.
type DirectoryOmissionSamples[Audit any] struct {
	samples []sampledOmission[Audit]
}

type sampledOmission[Audit any] struct {
	omission SourceOmission
	audit    Audit
	key      string
}

func (s DirectoryOmissionSamples[Audit]) Len() int { return len(s.samples) }

func (s DirectoryOmissionSamples[Audit]) All(yield func(SourceOmission, Audit) bool) {
	for _, sample := range s.samples {
		if !yield(sample.omission, sample.audit) {
			return
		}
	}
}

func containsReason[Audit any](samples []sampledOmission[Audit], reason SourceOmissionReason) bool {
	return slices.ContainsFunc(samples, func(sample sampledOmission[Audit]) bool {
		return sample.omission.Reason == reason
	})
}

func compareSampledOmissions[Audit any](left, right sampledOmission[Audit]) int {
	return cmp.Or(
		cmp.Compare(left.key, right.key),
		cmp.Compare(left.omission.Name, right.omission.Name),
		cmp.Compare(left.omission.Reason, right.omission.Reason),
	)
}

// Retain protects the first item of each reason. Evicting the last repeat
// preserves both the smallest representative and the earliest remaining
// names regardless of when a new reason appears.
func (s *DirectoryOmissionSamples[Audit]) Retain(omission SourceOmission, audit Audit) {
	item := sampledOmission[Audit]{omission: omission, audit: audit, key: omission.portableSortKey()}
	samples := s.samples
	if len(samples) == MaxDirectoryOmissionSamples &&
		compareSampledOmissions(item, samples[len(samples)-1]) >= 0 && containsReason(samples, omission.Reason) {
		return
	}
	index, _ := slices.BinarySearchFunc(samples, item, compareSampledOmissions[Audit])
	samples = slices.Insert(samples, index, item)
	if len(samples) > MaxDirectoryOmissionSamples {
		// Even if new causes eventually outnumber the slots, keep the
		// earliest representatives in name order within the fixed budget.
		evict := len(samples) - 1
		for i := evict; i > 0; i-- {
			if containsReason(samples[:i], samples[i].omission.Reason) {
				evict = i
				break
			}
		}
		samples = slices.Delete(samples, evict, evict+1)
	}
	s.samples = samples
}
