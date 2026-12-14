package humanoutput

import (
	"strings"
	"testing"

	"github.com/windshare/windshare/cmd/wind/internal/terminalcanvas"
	"github.com/windshare/windshare/core/catalog"
)

func TestSourceOmissionsCountNounsAgreeWithCounts(t *testing.T) {
	symlink := catalog.SourceOmission{Name: "link", Reason: catalog.SourceOmissionSymbolicLink}
	for _, test := range []struct {
		name    string
		summary catalog.SourceOmissions
		want    []string
		reject  []string
	}{
		{
			name:    "one skipped item",
			summary: catalog.SourceOmissions{DirectoryPath: "/src", Count: 1, Samples: []catalog.SourceOmission{symlink}},
			want:    []string{"Sharing skipped 1 source item in /src"},
			reject:  []string{"1 source items", "more skipped"},
		},
		{
			name:    "one unsampled item",
			summary: catalog.SourceOmissions{DirectoryPath: "/src", Count: 2, Samples: []catalog.SourceOmission{symlink}},
			want:    []string{"Sharing skipped 2 source items in /src", "  1 more skipped item; examples above are limited."},
			reject:  []string{"1 more skipped items"},
		},
		{
			name:    "several unsampled items",
			summary: catalog.SourceOmissions{DirectoryPath: "/src", Count: 1001, Samples: []catalog.SourceOmission{symlink}},
			want:    []string{"Sharing skipped 1,001 source items in /src", "  1,000 more skipped items; examples above are limited."},
		},
		{
			name: "too deep item names the limit",
			summary: catalog.SourceOmissions{DirectoryPath: "/src", Count: 1, Samples: []catalog.SourceOmission{
				{Name: "deep", Reason: catalog.SourceOmissionPathTooDeep},
			}},
			want:   []string{"  deep: nested more than 256 levels deep, counting the shared folder; move it closer to the shared folder"},
			reject: []string{"source item not included"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			harness := newRenderHarness(t, terminalcanvas.Capabilities{}, false)
			harness.renderer.RenderSourceOmissions(test.summary)
			output := harness.buffer.String()
			for _, want := range test.want {
				if !strings.Contains(output, want) {
					t.Errorf("output lacks %q:\n%s", want, output)
				}
			}
			for _, reject := range test.reject {
				if strings.Contains(output, reject) {
					t.Errorf("output contains %q:\n%s", reject, output)
				}
			}
		})
	}
}

func TestSourceOmissionsDoesNotUnderflowWhenCountBelowSamples(t *testing.T) {
	t.Parallel()
	samples := []catalog.SourceOmission{
		{Name: "link-a", Reason: catalog.SourceOmissionSymbolicLink},
		{Name: "link-b", Reason: catalog.SourceOmissionSymbolicLink},
	}
	for _, count := range []uint64{0, 1} {
		harness := newRenderHarness(t, terminalcanvas.Capabilities{}, false)
		harness.renderer.RenderSourceOmissions(catalog.SourceOmissions{
			DirectoryPath: "/src",
			Count:         count,
			Samples:       samples,
		})
		if output := harness.buffer.String(); strings.Contains(output, "more skipped") {
			t.Errorf("count=%d emitted unexpected unsampled line:\n%s", count, output)
		}
	}
}

func TestSourceOmissionsEscapesRejectedFormatCharsInUnrepresentableNames(t *testing.T) {
	t.Parallel()
	harness := newRenderHarness(t, terminalcanvas.Capabilities{}, false)
	harness.renderer.RenderSourceOmissions(catalog.SourceOmissions{
		DirectoryPath: "/src",
		Count:         1,
		Samples: []catalog.SourceOmission{
			{
				Name:   "hidden\u200b\ufeff.txt",
				Reason: catalog.SourceOmissionName,
				Detail: "invalid catalog name: unsupported control or format character U+200B",
			},
		},
	})
	if output := harness.buffer.String(); !strings.Contains(output, `  hidden\u200b\ufeff.txt:`) {
		t.Fatalf("unrepresentable omission name did not reveal invisible format chars:\n%s", output)
	}
}
