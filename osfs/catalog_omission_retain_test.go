package osfs

import (
	"cmp"
	"fmt"
	"math/rand"
	"slices"
	"testing"

	"github.com/windshare/windshare/core/catalog"
)

func TestRetainSampleKeepsSmallestNamesWithTheirAudits(t *testing.T) {
	// Deliberately reverse the order in memory: filesystem enumeration need
	// not match creation order and thousands of symlinks slow down Windows.
	const total = 3000
	var result catalogOmissions
	for index := total - 1; index >= 0; index-- {
		result.retainSample(
			catalog.SourceOmission{Name: fmt.Sprintf("Ñandú-é-%04d-Ω", index), Reason: catalog.SourceOmissionCloudPlaceholder},
			sourceEntryAudit{bsdFlags: uint32(index + 1)},
		)
	}
	if len(result.samples) != catalog.MaxSourceOmissionSamples {
		t.Fatalf("samples=%d", len(result.samples))
	}
	for i, item := range result.samples {
		want := fmt.Sprintf("Ñandú-é-%04d-Ω", i)
		if item.omission.Name != want || item.audit.bsdFlags != uint32(i+1) {
			t.Fatalf("index %d: sample=%q audit=%d want %q/%d", i, item.omission.Name, item.audit.bsdFlags, want, i+1)
		}
	}
}

// The reference implementation can sort the whole input, then reserve one
// slot per cause before filling the rest. Production must do this online.
func referenceSamples(all []catalog.SourceOmission) []catalog.SourceOmission {
	compare := func(a, b catalog.SourceOmission) int {
		return cmp.Or(cmp.Compare(a.NameKey(), b.NameKey()), cmp.Compare(a.Name, b.Name), cmp.Compare(a.Reason, b.Reason))
	}
	slices.SortFunc(all, compare)
	seen := make(map[catalog.SourceOmissionReason]bool)
	var selected, repeats []catalog.SourceOmission
	for _, item := range all {
		if seen[item.Reason] {
			repeats = append(repeats, item)
		} else {
			seen[item.Reason] = true
			selected = append(selected, item)
		}
	}
	selected = append(selected, repeats[:min(len(repeats), catalog.MaxSourceOmissionSamples-len(selected))]...)
	slices.SortFunc(selected, compare)
	return selected
}

func TestRetainSampleMatchesSelectionAcrossOrders(t *testing.T) {
	names := []string{"b", "B", "a", "é", "É", "e\u0301", "f1", "f10", "f2", "Ω", "ω", "dup", "Z9", "z8", "m", "M", "n", "ñ", "Ñ", "q", "Q", "r", "bad\xff"}
	reasons := []catalog.SourceOmissionReason{
		catalog.SourceOmissionSymbolicLink, catalog.SourceOmissionSpecialFile, catalog.SourceOmissionAccessDenied,
		catalog.SourceOmissionCloudPlaceholder, catalog.SourceOmissionName, catalog.SourceOmissionReparsePoint,
	}
	random := rand.New(rand.NewSource(26))
	for trial := range 100 {
		var all []catalog.SourceOmission
		for range 5 + random.Intn(50) {
			all = append(all, catalog.SourceOmission{Name: names[random.Intn(len(names))], Reason: reasons[random.Intn(len(reasons))]})
		}
		want := referenceSamples(slices.Clone(all))
		for range 3 {
			random.Shuffle(len(all), func(i, j int) { all[i], all[j] = all[j], all[i] })
			var result catalogOmissions
			for _, item := range all {
				result.retainSample(item, sourceEntryAudit{})
			}
			var got []catalog.SourceOmission
			for _, sample := range result.samples {
				got = append(got, sample.omission)
			}
			if !slices.Equal(got, want) {
				t.Fatalf("trial %d: retained=%+v want %+v", trial, got, want)
			}
		}
	}
}

func TestRetainSampleProtectsLateReasonAndUpdatesItsRepresentative(t *testing.T) {
	var result catalogOmissions
	for i := range catalog.MaxSourceOmissionSamples {
		result.retainSample(catalog.SourceOmission{Name: fmt.Sprintf("a-%02d", i), Reason: catalog.SourceOmissionSymbolicLink}, sourceEntryAudit{})
	}
	for _, name := range []string{"z", "y", "x"} {
		result.retainSample(catalog.SourceOmission{Name: name, Reason: catalog.SourceOmissionAccessDenied}, sourceEntryAudit{})
	}
	result.retainSample(catalog.SourceOmission{Name: "a-00", Reason: catalog.SourceOmissionSymbolicLink}, sourceEntryAudit{})
	last := result.samples[len(result.samples)-1].omission
	if len(result.samples) != catalog.MaxSourceOmissionSamples || last.Name != "x" || last.Reason != catalog.SourceOmissionAccessDenied {
		t.Fatalf("lost the first denied item by name: %+v", result.samples)
	}
}
