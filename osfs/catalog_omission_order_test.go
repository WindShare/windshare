package osfs

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/windshare/windshare/core/catalog"
)

func scanOmissionsForTest(t *testing.T, root string) catalog.SourceOmissions {
	t.Helper()
	var reports []catalog.SourceOmissions
	synthetic := catalog.DirectoryID{1}
	source, err := NewSelectedCatalogSource(SelectedCatalogSourceConfig{
		Paths: []string{root}, SyntheticRoot: synthetic,
		Omissions: catalog.SourceOmissionObserverFunc(func(value catalog.SourceOmissions) {
			reports = append(reports, value)
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = source.Close() })
	commitSourceDirectory(t, source, synthetic)
	if len(reports) != 1 {
		t.Fatalf("reports=%+v", reports)
	}
	return reports[0]
}

func symlinkOrSkip(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlink creation unavailable: %v", err)
	}
}

func sampleNames(report catalog.SourceOmissions) []string {
	names := make([]string, 0, len(report.Samples))
	for _, sample := range report.Samples {
		names = append(names, sample.Name)
	}
	return names
}

// With only one reason, every slot can go to the earliest names.
func TestSkippedItemsWithOneReasonKeepTheFirstNames(t *testing.T) {
	for _, order := range [][]int{{0, 1, 2}, {2, 1, 0}, {1, 2, 0}} {
		t.Run(fmt.Sprint(order), func(t *testing.T) {
			root := t.TempDir()
			const omitted = catalog.MaxDirectoryOmissionSamples + 4
			groups := make([][]string, 3)
			for index := range omitted {
				name := fmt.Sprintf("link-%02d", index)
				groups[index%3] = append(groups[index%3], name)
			}
			for _, group := range order {
				for _, name := range groups[group] {
					symlinkOrSkip(t, "target", filepath.Join(root, name))
				}
			}
			report := scanOmissionsForTest(t, root)
			if report.Count != omitted {
				t.Fatalf("count=%d want %d", report.Count, omitted)
			}
			var want []string
			for index := range catalog.MaxDirectoryOmissionSamples {
				want = append(want, fmt.Sprintf("link-%02d", index))
			}
			if got := sampleNames(report); !slices.Equal(got, want) {
				t.Fatalf("samples=%v want %v", got, want)
			}
		})
	}
}

func TestSkippedItemSamplesBelowTheLimitAreListedInNameOrder(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"foxtrot", "echo", "delta", "charlie", "bravo", "alpha"} {
		symlinkOrSkip(t, "target", filepath.Join(root, name))
	}
	report := scanOmissionsForTest(t, root)
	want := []string{"alpha", "bravo", "charlie", "delta", "echo", "foxtrot"}
	if got := sampleNames(report); report.Count != 6 || !slices.Equal(got, want) {
		t.Fatalf("count=%d samples=%v want %v", report.Count, got, want)
	}
}

func TestCollidingSiblingsJoinSkippedItemSamplesInNameOrder(t *testing.T) {
	root := requireCaseSensitiveTempDir(t)
	for _, name := range []string{"mike", "november", "papa"} {
		symlinkOrSkip(t, "target", filepath.Join(root, name))
	}
	for _, name := range []string{"Alpha", "alpha", "Zulu", "zulu"} {
		if err := os.Mkdir(filepath.Join(root, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	report := scanOmissionsForTest(t, root)
	want := []string{"Alpha", "mike", "november", "papa", "Zulu"}
	if got := sampleNames(report); report.Count != 7 || !slices.Equal(got, want) {
		t.Fatalf("count=%d samples=%v want %v", report.Count, got, want)
	}
}

func TestCollisionFloodPreservesOtherReasonsAndCounts(t *testing.T) {
	root := requireCaseSensitiveTempDir(t)
	const pairs = catalog.MaxDirectoryOmissionSamples + 1
	var want []string
	for i := range pairs {
		for _, prefix := range []string{"A", "a"} {
			name := fmt.Sprintf("%s%02d", prefix, i)
			if err := os.Mkdir(filepath.Join(root, name), 0o700); err != nil {
				t.Fatal(err)
			}
			if prefix == "A" {
				want = append(want, name)
			}
		}
	}
	const invalid = "z\u200b"
	if err := os.Mkdir(filepath.Join(root, invalid), 0o700); err != nil {
		t.Fatal(err)
	}
	report := scanOmissionsForTest(t, root)
	want = append(want[:catalog.MaxDirectoryOmissionSamples-1], invalid)
	if got := sampleNames(report); !slices.Equal(got, want) {
		t.Fatalf("samples=%v want %v", got, want)
	}
	if report.Count != 2*pairs+1 || report.ReasonCounts[catalog.SourceOmissionNameCollision] != 2*pairs ||
		report.ReasonCounts[catalog.SourceOmissionName] != 1 {
		t.Fatalf("count=%d reasons=%v", report.Count, report.ReasonCounts)
	}
}

func TestLateCollisionsDisplaceRedundantEnumerationSamples(t *testing.T) {
	root := requireCaseSensitiveTempDir(t)
	for i := range catalog.MaxDirectoryOmissionSamples {
		symlinkOrSkip(t, "target", filepath.Join(root, fmt.Sprintf("a%02d", i)))
	}
	for _, name := range []string{"Z", "z"} {
		if err := os.Mkdir(filepath.Join(root, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	report := scanOmissionsForTest(t, root)
	if len(report.Samples) != catalog.MaxDirectoryOmissionSamples || report.ReasonCounts[catalog.SourceOmissionNameCollision] != 2 ||
		report.ReasonCounts[catalog.SourceOmissionSymbolicLink] != catalog.MaxDirectoryOmissionSamples {
		t.Fatalf("report=%+v", report)
	}
	if last := report.Samples[len(report.Samples)-1]; last.Name != "Z" || !slices.Equal(last.ConflictingNames(), []string{"z"}) || last.Reason != catalog.SourceOmissionNameCollision {
		t.Fatalf("lost collision or partner: %+v", last)
	}
}
