package osfs

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/windshare/windshare/core/catalog"
)

// BenchmarkScanDirectoryOmittedSymlinks measures scanning one directory whose
// children are all symbolic links, with the omission observer enabled, as the
// share sender does.
func BenchmarkScanDirectoryOmittedSymlinks(b *testing.B) {
	longASCII := strings.Repeat("abcdefghij", 19) + "abcdef"
	for _, names := range []struct {
		kind string
		name func(index int) string
	}{
		{"unicode", func(index int) string { return fmt.Sprintf("Ñandú-é-%06d-Ω", index) }},
		{"long-ascii", func(index int) string { return fmt.Sprintf("%s-%06d", longASCII, index) }},
		{"short-ascii", func(index int) string { return fmt.Sprintf("link-%06d", index) }},
	} {
		for _, count := range []int{10_000, 100_000} {
			b.Run(fmt.Sprintf("%s/%d", names.kind, count), func(b *testing.B) {
				root := b.TempDir()
				for index := range count {
					if err := os.Symlink("target", filepath.Join(root, names.name(index))); err != nil {
						b.Skipf("symlink creation unavailable: %v", err)
					}
				}
				source, err := NewSelectedCatalogSource(SelectedCatalogSourceConfig{
					Paths: []string{root}, SyntheticRoot: catalog.DirectoryID{1},
					Omissions: catalog.SourceOmissionObserverFunc(func(catalog.SourceOmissions) {}),
				})
				if err != nil {
					b.Fatal(err)
				}
				b.Cleanup(func() { _ = source.Close() })
				directory := source.SelectedRoots()[0]
				b.ReportAllocs()
				b.ResetTimer()
				for range b.N {
					result, err := source.ScanDirectory(b.Context(), catalog.ScanRequest{
						Directory: directory, AttemptID: catalog.ScanAttemptID{2},
						Generation: catalog.DirectoryGeneration{3}, Work: &countingScanWork{},
						Children: &collectingScanChildren{},
					})
					if err != nil {
						b.Fatal(err)
					}
					result.PublishOmissions(0, nil)
					if result.OmittedCount != uint64(count) {
						b.Fatalf("omitted=%d want %d", result.OmittedCount, count)
					}
				}
			})
		}
	}
}
