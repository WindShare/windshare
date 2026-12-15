package humanoutput

import (
	"strconv"
	"strings"
	"testing"

	"github.com/windshare/windshare/cmd/wind/internal/terminalcanvas"
	"github.com/windshare/windshare/core/catalog"
)

func TestSourcePathOmissionsReportApplicableLimit(t *testing.T) {
	for reason, limit := range map[catalog.SourceOmissionReason]int{
		catalog.SourceOmissionPathTooDeep: catalog.MaxPathDepth,
		catalog.SourceOmissionPathTooLong: catalog.MaxPathBytes,
	} {
		got := sourceOmissionReason(catalog.SourceOmission{Reason: reason})
		if !strings.Contains(got, strconv.Itoa(limit)) {
			t.Errorf("%s should report limit %d, got %q", reason, limit, got)
		}
	}
}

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

func TestNeedsSkippedDirectoryNote(t *testing.T) {
	link := catalog.SourceOmission{Reason: catalog.SourceOmissionSymbolicLink}
	special := catalog.SourceOmission{Reason: catalog.SourceOmissionSpecialFile}
	junction := catalog.SourceOmission{Reason: catalog.SourceOmissionReparsePoint}
	denied := catalog.SourceOmission{Reason: catalog.SourceOmissionAccessDenied}
	links := make([]catalog.SourceOmission, catalog.MaxDirectoryOmissionSamples)
	for i := range links {
		links[i] = link
	}

	for _, test := range []struct {
		name    string
		count   uint64
		samples []catalog.SourceOmission
		want    bool
	}{
		{"links and special files", 2, []catalog.SourceOmission{link, special}, false},
		{"directory junction", 1, []catalog.SourceOmission{junction}, true},
		{"possible directory after a link", 2, []catalog.SourceOmission{link, denied}, true},
		{"all links listed", catalog.MaxDirectoryOmissionSamples, links, false},
		{"one unlisted item", catalog.MaxDirectoryOmissionSamples + 1, links, true},
		{"no samples", 1, nil, true},
		{"count below samples", 1, []catalog.SourceOmission{link, special}, false},
	} {
		summary := catalog.SourceOmissions{Count: test.count, Samples: test.samples}
		if got := needsSkippedDirectoryNote(summary); got != test.want {
			t.Errorf("%s: needsSkippedDirectoryNote = %t, want %t", test.name, got, test.want)
		}
	}
}
