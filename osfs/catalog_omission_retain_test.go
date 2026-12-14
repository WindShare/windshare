package osfs

import (
	"fmt"
	"math/rand"
	"slices"
	"testing"

	"github.com/windshare/windshare/core/catalog"
)

func TestRetainSampleKeepsSmallestNamesWithTheirAudits(t *testing.T) {
	var result catalogOmissions
	total := catalog.MaxSourceOmissionSamples + 5
	for index := total - 1; index >= 0; index-- {
		name := fmt.Sprintf("n-%02d", index)
		result.retainSample(
			catalog.SourceOmission{Name: name, Reason: catalog.SourceOmissionSymbolicLink},
			sourceEntryAudit{bsdFlags: uint32(index + 1)},
		)
	}
	if len(result.samples) != catalog.MaxSourceOmissionSamples || len(result.audits) != catalog.MaxSourceOmissionSamples {
		t.Fatalf("samples=%d audits=%d", len(result.samples), len(result.audits))
	}
	for index := range result.samples {
		want := fmt.Sprintf("n-%02d", index)
		if result.samples[index].Name != want || result.audits[index].bsdFlags != uint32(index+1) {
			t.Fatalf("index %d: sample=%q audit=%d want %q/%d", index, result.samples[index].Name, result.audits[index].bsdFlags, want, index+1)
		}
	}
}

// Retained samples that share a name are ordered by reason, whatever order
// they arrive in, including when the list is already full.
func TestRetainSampleBreaksDuplicateNameTiesByReason(t *testing.T) {
	reasons := []catalog.SourceOmissionReason{
		catalog.SourceOmissionAccessDenied,
		catalog.SourceOmissionSpecialFile,
		catalog.SourceOmissionSymbolicLink,
	}
	for _, filler := range []int{0, catalog.MaxSourceOmissionSamples} {
		var result catalogOmissions
		for index := range filler {
			result.retainSample(catalog.SourceOmission{Name: fmt.Sprintf("z-%02d", index), Reason: catalog.SourceOmissionSymbolicLink}, sourceEntryAudit{})
		}
		for _, reason := range reasons {
			result.retainSample(catalog.SourceOmission{Name: "dup", Reason: reason}, sourceEntryAudit{})
		}
		for _, reason := range []catalog.SourceOmissionReason{reasons[1], reasons[0], reasons[2]} {
			result.retainSample(catalog.SourceOmission{Name: "dup", Reason: reason}, sourceEntryAudit{})
		}
		var got []catalog.SourceOmissionReason
		for _, sample := range result.samples {
			if sample.Name == "dup" {
				got = append(got, sample.Reason)
			}
		}
		var want []catalog.SourceOmissionReason
		for _, reason := range slices.Sorted(slices.Values(reasons)) {
			want = append(want, reason, reason)
		}
		if len(result.samples) > catalog.MaxSourceOmissionSamples || !slices.Equal(got, want) {
			t.Fatalf("filler=%d duplicate reasons=%v want %v (samples=%d)", filler, got, want, len(result.samples))
		}
	}
}

// The cheap comparisons used once the list is full must agree with comparing
// fully computed sibling keys.
func TestCompareSourceOmissionToKeyMatchesFullComparison(t *testing.T) {
	names := []string{
		"alpha", "Alpha", "ALPHA", "beta", "Beta", "f1", "f10", "f2", "", "a", "A",
		"Ñandú", "ñandú", "ñandú", "Ωmega", "ωmega", "é", "é", "z", "Z",
		"straße", "STRASSE", "Ａbc", "abc-é", "İ",
	}
	reasons := []catalog.SourceOmissionReason{catalog.SourceOmissionSymbolicLink, catalog.SourceOmissionSpecialFile}
	decidedCount := 0
	for _, leftName := range names {
		for _, rightName := range names {
			for _, leftReason := range reasons {
				for _, rightReason := range reasons {
					left := catalog.SourceOmission{Name: leftName, Reason: leftReason}
					right := catalog.SourceOmission{Name: rightName, Reason: rightReason}
					want := compareSourceOmissions(left, right)
					if order, decided := compareSourceOmissionToKey(left, right, catalog.SiblingNameKey(rightName)); decided {
						decidedCount++
						if (order < 0) != (want < 0) || (order > 0) != (want > 0) {
							t.Fatalf("cheap compare(%q/%s, %q/%s)=%d, full=%d", leftName, leftReason, rightName, rightReason, order, want)
						}
					}
				}
			}
		}
	}
	if decidedCount == 0 {
		t.Fatal("cheap comparison never decided")
	}
}

// Random insertion orders, including duplicate names, must retain exactly the
// samples that sorting every omission and truncating would keep.
func TestRetainSampleMatchesSortAndTruncate(t *testing.T) {
	names := []string{"b", "B", "a", "é", "É", "é", "f1", "f10", "f2", "Ω", "ω", "dup", "dup", "Z9", "z8", "m", "M", "n", "ñ", "Ñ", "q", "Q", "r"}
	reasons := []catalog.SourceOmissionReason{catalog.SourceOmissionSymbolicLink, catalog.SourceOmissionSpecialFile, catalog.SourceOmissionAccessDenied}
	random := rand.New(rand.NewSource(26))
	for trial := range 200 {
		var all []catalog.SourceOmission
		var result catalogOmissions
		for range 5 + random.Intn(40) {
			omission := catalog.SourceOmission{Name: names[random.Intn(len(names))], Reason: reasons[random.Intn(len(reasons))]}
			all = append(all, omission)
			result.retainSample(omission, sourceEntryAudit{})
		}
		slices.SortStableFunc(all, compareSourceOmissions)
		want := all[:min(len(all), catalog.MaxSourceOmissionSamples)]
		if !slices.Equal(result.samples, want) {
			t.Fatalf("trial %d: retained=%+v want %+v", trial, result.samples, want)
		}
		for index, key := range result.keys {
			if key != catalog.SiblingNameKey(result.samples[index].Name) {
				t.Fatalf("trial %d: cached key %d is stale", trial, index)
			}
		}
	}
}
