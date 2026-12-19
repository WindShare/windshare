package catalog

import (
	"cmp"
	"fmt"
	"math/rand"
	"slices"
	"testing"
)

func TestRetainSampleKeepsSmallestNamesWithTheirAudits(t *testing.T) {
	// Deliberately reverse the order in memory: filesystem enumeration need
	// not match creation order and thousands of symlinks slow down Windows.
	const total = 3000
	var result DirectoryOmissionSamples[int]
	for index := total - 1; index >= 0; index-- {
		result.Retain(
			SourceOmission{Name: fmt.Sprintf("Ñandú-é-%04d-Ω", index), Reason: SourceOmissionCloudPlaceholder},
			index+1,
		)
	}
	if result.Len() != MaxDirectoryOmissionSamples {
		t.Fatalf("samples=%d", result.Len())
	}
	for i, item := range result.samples {
		want := fmt.Sprintf("Ñandú-é-%04d-Ω", i)
		if item.omission.Name != want || item.audit != i+1 {
			t.Fatalf("index %d: sample=%q audit=%d want %q/%d", i, item.omission.Name, item.audit, want, i+1)
		}
	}
}

// The reference implementation can sort the whole input, then reserve one
// slot per cause before filling the rest. Production must do this online.
func referenceSamples(all []SourceOmission) []SourceOmission {
	compare := func(a, b SourceOmission) int {
		return cmp.Or(cmp.Compare(a.portableSortKey(), b.portableSortKey()), cmp.Compare(a.Name, b.Name), cmp.Compare(a.Reason, b.Reason))
	}
	slices.SortFunc(all, compare)
	seen := make(map[SourceOmissionReason]bool)
	var selected, repeats []SourceOmission
	for _, item := range all {
		if seen[item.Reason] {
			repeats = append(repeats, item)
		} else {
			seen[item.Reason] = true
			selected = append(selected, item)
		}
	}
	selected = append(selected, repeats[:min(len(repeats), MaxDirectoryOmissionSamples-len(selected))]...)
	slices.SortFunc(selected, compare)
	return selected
}

func TestRetainSampleMatchesSelectionAcrossOrders(t *testing.T) {
	names := []string{"b", "B", "a", "é", "É", "e\u0301", "f1", "f10", "f2", "Ω", "ω", "dup", "Z9", "z8", "m", "M", "n", "ñ", "Ñ", "q", "Q", "r", "bad\xff"}
	reasons := []SourceOmissionReason{
		SourceOmissionSymbolicLink, SourceOmissionSpecialFile, SourceOmissionAccessDenied,
		SourceOmissionCloudPlaceholder, SourceOmissionName, SourceOmissionReparsePoint,
	}
	random := rand.New(rand.NewSource(26))
	for trial := range 100 {
		var all []SourceOmission
		for range 5 + random.Intn(50) {
			all = append(all, SourceOmission{Name: names[random.Intn(len(names))], Reason: reasons[random.Intn(len(reasons))]})
		}
		want := referenceSamples(slices.Clone(all))
		for range 3 {
			random.Shuffle(len(all), func(i, j int) { all[i], all[j] = all[j], all[i] })
			var result DirectoryOmissionSamples[int]
			for _, item := range all {
				result.Retain(item, 0)
			}
			var got []SourceOmission
			for sample := range result.All {
				got = append(got, sample)
			}
			if !slices.Equal(got, want) {
				t.Fatalf("trial %d: retained=%+v want %+v", trial, got, want)
			}
		}
	}
}

func TestDirectoryOmissionSamplesBoundEvenWhenReasonsOutnumberSlots(t *testing.T) {
	var result DirectoryOmissionSamples[int]
	for i := MaxDirectoryOmissionSamples + 3; i >= 0; i-- {
		name := fmt.Sprintf("cause-%02d", i)
		result.Retain(SourceOmission{Name: name, Reason: SourceOmissionReason(name)}, i)
	}
	if result.Len() != MaxDirectoryOmissionSamples || result.samples[result.Len()-1].audit != MaxDirectoryOmissionSamples-1 {
		t.Fatalf("unexpected retained examples: %+v", result.samples)
	}
}

func TestRetainSampleProtectsLateReasonAndUpdatesItsRepresentative(t *testing.T) {
	var result DirectoryOmissionSamples[int]
	for i := range MaxDirectoryOmissionSamples {
		result.Retain(SourceOmission{Name: fmt.Sprintf("a-%02d", i), Reason: SourceOmissionSymbolicLink}, 0)
	}
	for _, name := range []string{"z", "y", "x"} {
		result.Retain(SourceOmission{Name: name, Reason: SourceOmissionAccessDenied}, 0)
	}
	result.Retain(SourceOmission{Name: "a-00", Reason: SourceOmissionSymbolicLink}, 0)
	last := result.samples[result.Len()-1].omission
	if result.Len() != MaxDirectoryOmissionSamples || last.Name != "x" || last.Reason != SourceOmissionAccessDenied {
		t.Fatalf("lost the first denied item by name: %+v", result.samples)
	}
}
