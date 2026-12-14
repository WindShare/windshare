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
	const directoryNote = "A skipped directory counts as one item"
	sample := func(name string, reason catalog.SourceOmissionReason) catalog.SourceOmission {
		omission := catalog.SourceOmission{Name: name, Reason: reason}
		if reason.RequiresDetail() {
			omission.Detail = "detail"
		}
		return omission
	}
	for _, test := range []struct {
		name     string
		count    uint64
		samples  []catalog.SourceOmission
		wantNote bool
		wantFix  string
	}{
		{name: "one symbolic link", count: 1, samples: []catalog.SourceOmission{sample("link", catalog.SourceOmissionSymbolicLink)}, wantFix: "  Fix the source and share again to include it."},
		{name: "one special file", count: 1, samples: []catalog.SourceOmission{sample("fifo", catalog.SourceOmissionSpecialFile)}, wantFix: "  Fix the source and share again to include it."},
		{name: "one reparse point", count: 1, samples: []catalog.SourceOmission{sample("junction", catalog.SourceOmissionReparsePoint)}, wantFix: "  Fix the source and share again to include it."},
		{name: "link and special file", count: 2, samples: []catalog.SourceOmission{sample("link", catalog.SourceOmissionSymbolicLink), sample("fifo", catalog.SourceOmissionSpecialFile)}, wantFix: "  Fix the source and share again to include them."},
		{name: "unlisted items may be directories", count: 20, samples: []catalog.SourceOmission{sample("link", catalog.SourceOmissionSymbolicLink)}, wantNote: true},
		{name: "access denied", count: 1, samples: []catalog.SourceOmission{sample("private", catalog.SourceOmissionAccessDenied)}, wantNote: true},
		{name: "name collision", count: 2, samples: []catalog.SourceOmission{sample("A", catalog.SourceOmissionNameCollision), sample("a", catalog.SourceOmissionNameCollision)}, wantNote: true},
		{name: "unrepresentable name", count: 1, samples: []catalog.SourceOmission{sample("bad", catalog.SourceOmissionName)}, wantNote: true},
		{name: "cloud placeholder", count: 1, samples: []catalog.SourceOmission{sample("cloud", catalog.SourceOmissionCloudPlaceholder)}, wantNote: true},
		{name: "link beside a possible directory", count: 2, samples: []catalog.SourceOmission{sample("link", catalog.SourceOmissionSymbolicLink), sample("private", catalog.SourceOmissionAccessDenied)}, wantNote: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			harness := newRenderHarness(t, terminalcanvas.Capabilities{}, false)
			harness.renderer.RenderSourceOmissions(catalog.SourceOmissions{DirectoryPath: "/src", Count: test.count, Samples: test.samples})
			output := harness.buffer.String()
			if got := strings.Contains(output, directoryNote); got != test.wantNote {
				t.Fatalf("directory note present = %v, want %v:\n%s", got, test.wantNote, output)
			}
			if test.wantNote {
				if strings.Count(output, "Fix the source and share again") != 1 {
					t.Fatalf("directory note lost its single fix hint:\n%s", output)
				}
				return
			}
			if !strings.Contains(output, test.wantFix+"\n") || strings.Count(output, "Fix the source and share again") != 1 {
				t.Fatalf("output lacks exactly one %q:\n%s", test.wantFix, output)
			}
		})
	}
}
