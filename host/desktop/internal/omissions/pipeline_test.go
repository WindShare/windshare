package omissions

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"testing"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/liveshare"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/relayprofile"
	"github.com/windshare/windshare/osfs"
)

type rejectedChildren struct{}

func (rejectedChildren) Consume(uint64) error { return nil }
func (rejectedChildren) Add(context.Context, catalog.ScannedChild) error {
	return errors.New("unexpected accepted child")
}

func saturatedDirectoryReport(t *testing.T) catalog.SourceOmissions {
	t.Helper()
	// Invalid names fill the CLI budget without requiring native symlinks,
	// case-sensitive storage or permission changes on the test machine.
	root := t.TempDir()
	for i := range catalog.MaxDirectoryOmissionSamples {
		if err := os.Mkdir(filepath.Join(root, fmt.Sprintf("a%02d\u200b", i)), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	var directory catalog.SourceOmissions
	source, err := osfs.NewSelectedCatalogSource(osfs.SelectedCatalogSourceConfig{
		Paths: []string{root}, SyntheticRoot: catalog.DirectoryID{1},
		Omissions: catalog.SourceOmissionObserverFunc(func(report catalog.SourceOmissions) { directory = report }),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	scan, err := source.ScanDirectory(t.Context(), catalog.ScanRequest{
		Directory: source.SelectedRoots()[0], Work: rejectedChildren{}, Children: rejectedChildren{},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Admission can report both groups after native enumeration, but only one
	// fits the name-ordered samples. Both must reach the share's repair list.
	scan.PublishOmissions(5, []catalog.SourceOmission{
		catalog.NewSiblingCollisionOmission("Z1", "z1"),
		catalog.NewSiblingCollisionOmission("ZZ", "Zz", "zz"),
	})
	if len(directory.Samples) != catalog.MaxDirectoryOmissionSamples || directory.Samples[len(directory.Samples)-1].Name != "Z1" {
		t.Fatalf("unexpected directory samples: %+v", directory.Samples)
	}
	return directory
}

func TestDirectorySamplingThroughShareAndDesktopProjection(t *testing.T) {
	directory := saturatedDirectoryReport(t)
	app, err := engine.New(engine.Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := app.Close(t.Context()); err != nil {
			t.Error(err)
		}
	}()
	const denied, deep = catalog.SourceOmissionAccessDenied, catalog.SourceOmissionPathTooDeep
	// Stop before relay admission. The terminal snapshot must retain every
	// committed report even when the source subsequently becomes unavailable.
	stop := errors.New("source closed after reports")
	task, err := app.StartShare(t.Context(), engine.ShareRequest{
		RelayIntent: relayprofile.UseExplicit([]relayprofile.Candidate{{PublicURL: "https://relay.example"}}),
		Source: liveshare.FileSourceFactoryFunc(func(_ context.Context, binding liveshare.FileSourceContext) (liveshare.FileSource, error) {
			binding.Omissions.ObserveSourceOmissions(directory)
			binding.Omissions.ObserveSourceOmissions(directory)
			binding.Omissions.ObserveSourceOmissions(catalog.SourceOmissions{
				Directory: catalog.DirectoryID{2}, Parents: catalog.NewOmissionParents("docs", "team/2026/June"),
				Count: 3, ReasonCounts: catalog.SourceOmissionCounts{denied: 2, deep: 1},
				Issues: []catalog.SourceOmission{
					{Name: "archive", Reason: deep}, {Name: "contracts", Reason: denied}, {Name: "finance", Reason: denied},
				},
			})
			return nil, stop
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	if result, err := task.Wait(t.Context()); err != nil || !errors.Is(result.Err, stop) {
		t.Fatalf("unexpected task outcome: %v, %v", result.Err, err)
	}
	got := Project(task.Snapshot().SourceOmissions)
	want := catalog.SourceOmissionCounts{
		catalog.SourceOmissionName: catalog.MaxDirectoryOmissionSamples, catalog.SourceOmissionNameCollision: 5, denied: 2, deep: 1,
	}
	// Only the invalid names exceed the per-cause budget. A collision
	// represents all members even when just one spelling heads the example.
	const unlisted = catalog.MaxDirectoryOmissionSamples - catalog.MaxIssuesPerReason
	if got == nil || got.Count != directory.Count+3 || !maps.Equal(got.ReasonCounts, want) || got.RemainingCount != unlisted {
		t.Fatalf("lost or duplicated entries: %+v", got)
	}
	if len(got.Examples) != 7 || got.Examples[0].Name != "contracts" || got.Examples[1].Name != "finance" ||
		got.Examples[2].Name != "archive" || got.Examples[2].ParentHint != "docs/…/2026/June" {
		t.Fatalf("missing prioritized repairs: %+v", got.Examples)
	}
	if got.Examples[5].MemberCount != 2 || got.Examples[6].MemberCount != 3 {
		t.Fatalf("directory sample limit displaced a conflict group: %+v", got.Examples)
	}
}
