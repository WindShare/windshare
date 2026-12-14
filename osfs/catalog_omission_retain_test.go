package osfs

import (
	"fmt"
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
