package humanoutput

import (
	"fmt"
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

func TestSourceOmissionsDirectoryNoteOnlyWhenADirectoryCanBeSkipped(t *testing.T) {
	t.Parallel()
	const (
		flat   = "  A skipped directory counts as one item; none of its contents are shared. Fix the source and share again to include it."
		hedged = "  If a skipped item is a directory, it counts as one item; none of its contents are shared. Fix the source and share again to include them."
		one    = "  Fix the source and share again to include it."
		many   = "  Fix the source and share again to include them."
	)
	sample := func(name string, reason catalog.SourceOmissionReason) catalog.SourceOmission {
		omission := catalog.SourceOmission{Name: name, Reason: reason}
		if reason.RequiresDetail() {
			omission.Detail = "detail"
		}
		return omission
	}
	links := func(n int) []catalog.SourceOmission {
		samples := make([]catalog.SourceOmission, n)
		for index := range samples {
			samples[index] = sample(fmt.Sprintf("link%d", index), catalog.SourceOmissionSymbolicLink)
		}
		return samples
	}
	for _, test := range []struct {
		name    string
		count   uint64
		samples []catalog.SourceOmission
		want    string
	}{
		{name: "one symbolic link", count: 1, samples: links(1), want: one},
		{name: "one special file", count: 1, samples: []catalog.SourceOmission{sample("fifo", catalog.SourceOmissionSpecialFile)}, want: one},
		{name: "one reparse point", count: 1, samples: []catalog.SourceOmission{sample("junction", catalog.SourceOmissionReparsePoint)}, want: one},
		{name: "link and special file", count: 2, samples: []catalog.SourceOmission{sample("link", catalog.SourceOmissionSymbolicLink), sample("fifo", catalog.SourceOmissionSpecialFile)}, want: many},
		{name: "exactly the sample limit of links", count: catalog.MaxSourceOmissionSamples, samples: links(catalog.MaxSourceOmissionSamples), want: many},
		{name: "one link past the sample limit", count: catalog.MaxSourceOmissionSamples + 1, samples: links(catalog.MaxSourceOmissionSamples), want: hedged},
		{name: "many unlisted links", count: 20, samples: links(1), want: hedged},
		{name: "count below samples", count: 1, samples: links(2), want: many},
		{name: "access denied", count: 1, samples: []catalog.SourceOmission{sample("private", catalog.SourceOmissionAccessDenied)}, want: flat},
		{name: "name collision", count: 2, samples: []catalog.SourceOmission{sample("A", catalog.SourceOmissionNameCollision), sample("a", catalog.SourceOmissionNameCollision)}, want: flat},
		{name: "unrepresentable name", count: 1, samples: []catalog.SourceOmission{sample("bad", catalog.SourceOmissionName)}, want: flat},
		{name: "cloud placeholder", count: 1, samples: []catalog.SourceOmission{sample("cloud", catalog.SourceOmissionCloudPlaceholder)}, want: flat},
		{name: "link beside a possible directory", count: 2, samples: []catalog.SourceOmission{sample("link", catalog.SourceOmissionSymbolicLink), sample("private", catalog.SourceOmissionAccessDenied)}, want: flat},
		{name: "possible directory with unlisted items", count: 20, samples: []catalog.SourceOmission{sample("private", catalog.SourceOmissionAccessDenied)}, want: flat},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			harness := newRenderHarness(t, terminalcanvas.Capabilities{}, false)
			harness.renderer.RenderSourceOmissions(catalog.SourceOmissions{DirectoryPath: "/src", Count: test.count, Samples: test.samples})
			output := harness.buffer.String()
			if !strings.HasSuffix(output, test.want+"\n") {
				t.Fatalf("output does not end with %q:\n%s", test.want, output)
			}
			if strings.Count(output, "Fix the source and share again") != 1 {
				t.Fatalf("output must carry exactly one fix hint:\n%s", output)
			}
			if strings.Contains(test.want, "skipped item is a directory") != strings.Contains(output, "If a skipped item is a directory") ||
				strings.Contains(output, "A skipped directory counts") != strings.Contains(test.want, "A skipped directory counts") {
				t.Fatalf("directory wording mismatch:\n%s", output)
			}
		})
	}
}
