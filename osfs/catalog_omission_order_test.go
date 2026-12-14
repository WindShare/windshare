package osfs

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	"github.com/windshare/windshare/core/catalog"
)

func scanOmissionsForTest(t *testing.T, root string) catalog.SourceOmissions {
	t.Helper()
	var reports []catalog.SourceOmissions
	source, err := NewSelectedCatalogSource(SelectedCatalogSourceConfig{
		Paths: []string{root}, SyntheticRoot: catalog.DirectoryID{1},
		Omissions: catalog.SourceOmissionObserverFunc(func(value catalog.SourceOmissions) {
			reports = append(reports, value)
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = source.Close() })
	result, err := source.ScanDirectory(t.Context(), catalog.ScanRequest{
		Directory: source.SelectedRoots()[0], AttemptID: catalog.ScanAttemptID{2},
		Generation: catalog.DirectoryGeneration{3}, Work: &countingScanWork{},
		Children: &collectingScanChildren{},
	})
	if err != nil {
		t.Fatal(err)
	}
	result.PublishOmissions(0, nil)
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

// The listed skipped items must be the first ones by name, in name order,
// whatever order the filesystem returns directory entries in.
func TestSkippedItemSamplesAreTheFirstByNameInNameOrder(t *testing.T) {
	for _, order := range [][]int{{0, 1, 2}, {2, 1, 0}, {1, 2, 0}} {
		t.Run(fmt.Sprint(order), func(t *testing.T) {
			root := t.TempDir()
			const omitted = catalog.MaxSourceOmissionSamples + 4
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
			for index := range catalog.MaxSourceOmissionSamples {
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

// Colliding siblings are found after enumeration; they must join the listed
// examples by name instead of always following the enumeration samples.
func TestCollidingSiblingsJoinSkippedItemSamplesInNameOrder(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("creating siblings that differ only by letter case needs a case-sensitive filesystem")
	}
	root := t.TempDir()
	for _, name := range []string{"mike", "november", "papa"} {
		symlinkOrSkip(t, "target", filepath.Join(root, name))
	}
	for _, name := range []string{"Alpha", "alpha", "Zulu", "zulu"} {
		if err := os.Mkdir(filepath.Join(root, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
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
	report := reports[0]
	want := []string{"Alpha", "alpha", "mike", "november", "papa", "Zulu", "zulu"}
	if got := sampleNames(report); report.Count != 7 || !slices.Equal(got, want) {
		t.Fatalf("count=%d samples=%v want %v", report.Count, got, want)
	}
}

// When enumeration samples and colliding siblings together exceed the sample
// limit, the listed examples are the first ones by name across both groups.
func TestMergedSkippedItemSamplesBeyondTheLimitKeepTheFirstByName(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("creating siblings that differ only by letter case needs a case-sensitive filesystem")
	}
	root := t.TempDir()
	const links = 14
	for index := range links {
		symlinkOrSkip(t, "target", filepath.Join(root, fmt.Sprintf("m-%02d", index)))
	}
	for _, name := range []string{"Alpha", "alpha", "Beta", "beta"} {
		if err := os.Mkdir(filepath.Join(root, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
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
	report := reports[0]
	want := []string{"Alpha", "alpha", "Beta", "beta"}
	for index := range catalog.MaxSourceOmissionSamples - 4 {
		want = append(want, fmt.Sprintf("m-%02d", index))
	}
	if got := sampleNames(report); report.Count != links+4 || !slices.Equal(got, want) {
		t.Fatalf("count=%d samples=%v want %v", report.Count, got, want)
	}
}

func TestLargeDirectoryListsTheFirstSkippedItemsByName(t *testing.T) {
	root := t.TempDir()
	const omitted = 3000
	for index := omitted - 1; index >= 0; index-- {
		symlinkOrSkip(t, "target", filepath.Join(root, fmt.Sprintf("Ñandú-é-%04d-Ω", index)))
	}
	report := scanOmissionsForTest(t, root)
	var want []string
	for index := range catalog.MaxSourceOmissionSamples {
		want = append(want, fmt.Sprintf("Ñandú-é-%04d-Ω", index))
	}
	if got := sampleNames(report); report.Count != omitted || !slices.Equal(got, want) {
		t.Fatalf("count=%d samples=%v want %v", report.Count, got, want)
	}
}
