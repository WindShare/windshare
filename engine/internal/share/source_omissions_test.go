package share

import (
	"context"
	"strings"
	"testing"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/liveshare"
	"github.com/windshare/windshare/engine/internal/task"
)

func TestSourceOmissionsReachProductObservationsWithoutDiagnostics(t *testing.T) {
	var events []task.Event
	controller := NewController()
	observations := newObservations(task.Control{Emit: func(event task.Event) bool {
		events = append(events, event)
		return true
	}}, Request{})
	observations.bindController(controller)
	defer observations.complete()
	factory := observations.sourceFactory(liveshare.FileSourceFactoryFunc(func(_ context.Context, source liveshare.FileSourceContext) (liveshare.FileSource, error) {
		if source.Diagnostics.Enabled() || source.Omissions == nil {
			t.Fatal("source feedback depends on enabling diagnostic recording")
		}
		source.Omissions.ObserveSourceOmissions(catalog.SourceOmissions{
			Count:   2,
			Samples: []catalog.SourceOmission{{Name: "a", Reason: catalog.SourceOmissionSymbolicLink}},
			Issues:  []catalog.SourceOmission{{Name: "z", Reason: catalog.SourceOmissionAccessDenied}},
		})
		return nil, nil
	}))
	if _, err := factory.OpenFileSource(t.Context(), liveshare.FileSourceContext{}); err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 {
		t.Fatalf("product events=%+v", events)
	}
	event, ok := events[0].(SourceOmissionsObserved)
	if !ok || event.Summary.Count != 2 || len(event.Summary.Issues) != 0 || len(event.Summary.Samples) != 1 || event.Summary.Samples[0].Name != "a" {
		t.Fatalf("omission fact lost: %+v", events[0])
	}
	if snapshot, ok := controller.SourceOmissions(); !ok || len(snapshot.Issues) != 1 || snapshot.Issues[0].Name != "z" {
		t.Fatalf("share consumed directory samples: %+v", snapshot)
	}
}

func TestControllerAggregatesSourceOmissionsByDirectoryIDAndNotifiesOnChange(t *testing.T) {
	controller := NewController()
	notifications := 0
	obs := newObservations(task.Control{
		StateChanged: func() { notifications++ },
	}, Request{})
	obs.bindController(controller)
	defer obs.complete()

	dirA, _ := catalog.DirectoryIDFromBytes([]byte{1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1})
	dirB, _ := catalog.DirectoryIDFromBytes([]byte{2, 2, 2, 2, 2, 2, 2, 2, 2, 2, 2, 2, 2, 2, 2, 2})

	// Zero-count report must not notify or populate snapshot summary.
	obs.ObserveSourceOmissions(catalog.SourceOmissions{Directory: dirA, Count: 0})
	if notifications != 0 {
		t.Fatalf("zero omissions triggered %d notifications", notifications)
	}
	if _, ok := controller.SourceOmissions(); ok {
		t.Fatal("zero omissions produced a summary")
	}

	obs.ObserveSourceOmissions(catalog.SourceOmissions{
		Directory: dirA,
		Parents:   catalog.NewOmissionParents("ProjectA", ""),
		Count:     2,
		Issues: []catalog.SourceOmission{
			{Name: "a.docx", Reason: catalog.SourceOmissionCloudPlaceholder},
			{Name: "link", Reason: catalog.SourceOmissionSymbolicLink},
		},
	})
	// Duplicate report for the same DirectoryID is idempotent and does not notify again.
	obs.ObserveSourceOmissions(catalog.SourceOmissions{
		Directory: dirA,
		Count:     2,
		Issues:    []catalog.SourceOmission{{Name: "a.docx", Reason: catalog.SourceOmissionCloudPlaceholder}},
	})
	if notifications != 1 {
		t.Fatalf("notifications = %d, want 1", notifications)
	}

	// Second distinct directory aggregates count and bounds retained samples.
	manySamples := make([]catalog.SourceOmission, catalog.MaxDirectoryOmissionSamples)
	for i := range manySamples {
		manySamples[i] = catalog.SourceOmission{Name: "cloud.bin", Reason: catalog.SourceOmissionCloudPlaceholder}
	}
	obs.ObserveSourceOmissions(catalog.SourceOmissions{
		Directory: dirB,
		Parents:   catalog.NewOmissionParents("ProjectB", ""),
		Count:     uint64(len(manySamples)),
		Samples:   manySamples,
		Issues:    manySamples[:catalog.MaxIssuesPerReason],
	})
	if notifications != 2 {
		t.Fatalf("notifications = %d, want 2", notifications)
	}
	summary, ok := controller.SourceOmissions()
	if !ok || summary.Count != uint64(2+len(manySamples)) || len(summary.Issues) != 1+catalog.MaxIssuesPerReason {
		t.Fatalf("summary = %+v (ok=%v)", summary, ok)
	}
	if summary.Issues[0].Directory != dirA || summary.Issues[0].Parents.Ancestor(0) != "ProjectA" ||
		summary.Issues[2].Directory != dirB || summary.Issues[2].Parents.Ancestor(0) != "ProjectB" {
		t.Fatalf("examples lost directory context: %+v", summary.Issues)
	}
	if summary.Issues[0].Name != "a.docx" || summary.Issues[0].Reason != catalog.SourceOmissionCloudPlaceholder {
		t.Fatalf("first sample = %+v", summary.Issues[0])
	}
}

func TestControllerFinishReleasesOmittedDirIndexAndFreezesSummary(t *testing.T) {
	controller := NewController()
	notifications := 0
	obs := newObservations(task.Control{
		StateChanged: func() { notifications++ },
	}, Request{})
	obs.bindController(controller)
	defer obs.complete()

	dirA, _ := catalog.DirectoryIDFromBytes([]byte{1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1})
	dirB, _ := catalog.DirectoryIDFromBytes([]byte{2, 2, 2, 2, 2, 2, 2, 2, 2, 2, 2, 2, 2, 2, 2, 2})

	obs.ObserveSourceOmissions(catalog.SourceOmissions{
		Directory: dirA,
		Count:     2,
		Issues:    []catalog.SourceOmission{{Name: "a.docx", Reason: catalog.SourceOmissionCloudPlaceholder}},
	})
	if len(controller.omittedDirs) != 1 || notifications != 1 {
		t.Fatalf("omittedDirs=%d notifications=%d", len(controller.omittedDirs), notifications)
	}

	controller.finish(nil)
	if !controller.finished || controller.omittedDirs != nil {
		t.Fatalf("finish did not freeze and release omittedDirs: finished=%v omittedDirs=%v", controller.finished, controller.omittedDirs)
	}

	// Late reports after finish must not reallocate omittedDirs, double-count,
	// or emit spurious state-change notifications.
	obs.ObserveSourceOmissions(catalog.SourceOmissions{
		Directory: dirA,
		Count:     2,
		Issues:    []catalog.SourceOmission{{Name: "dup.docx", Reason: catalog.SourceOmissionCloudPlaceholder}},
	})
	obs.ObserveSourceOmissions(catalog.SourceOmissions{
		Directory: dirB,
		Count:     3,
		Issues:    []catalog.SourceOmission{{Name: "late.docx", Reason: catalog.SourceOmissionSymbolicLink}},
	})
	obs.ObserveSourceOmissions(catalog.SourceOmissions{
		Count:  4,
		Issues: []catalog.SourceOmission{{Name: "zero-dir.docx", Reason: catalog.SourceOmissionSpecialFile}},
	})
	if controller.omittedDirs != nil {
		t.Fatalf("late omission reallocated omittedDirs: %v", controller.omittedDirs)
	}
	if notifications != 1 {
		t.Fatalf("late omissions triggered notifications: got %d, want 1", notifications)
	}
	summary, ok := controller.SourceOmissions()
	if !ok || summary.Count != 2 || len(summary.Issues) != 1 || summary.Issues[0].Name != "a.docx" {
		t.Fatalf("terminal omission summary mutated: %+v (ok=%v)", summary, ok)
	}
}

func TestCollisionGroupsAndAccessIssuesSurviveAcrossDirectories(t *testing.T) {
	collision := catalog.NewSiblingCollisionOmission("A", "a")
	second := catalog.NewSiblingCollisionOmission("BB", "Bb", "bb")
	denied := catalog.SourceOmission{Name: "z-important", Reason: catalog.SourceOmissionAccessDenied}
	for _, later := range []bool{false, true} {
		controller := NewController()
		samples := []catalog.SourceOmission{collision, second}
		count := collision.EntryCount() + second.EntryCount()
		if later {
			for len(samples) < catalog.MaxDirectoryOmissionSamples {
				name := string(rune('C' + len(samples)))
				samples = append(samples, catalog.NewSiblingCollisionOmission(name, strings.ToLower(name)))
				count += 2
			}
		} else {
			samples = append(samples, denied)
			count++
		}
		controller.RecordSourceOmissions(catalog.SourceOmissions{
			Directory: catalog.DirectoryID{1}, Count: count, Samples: samples, Issues: samples,
		})
		if later {
			controller.RecordSourceOmissions(catalog.SourceOmissions{
				Directory: catalog.DirectoryID{2}, Count: 1, Issues: []catalog.SourceOmission{denied},
			})
		}
		preview, ok := controller.SourceOmissions()
		if !ok || len(preview.Issues) != 3 || preview.Issues[0].SourceOmission != collision ||
			preview.Issues[1].SourceOmission != second || preview.Issues[2].SourceOmission != denied || samples[1] != second {
			t.Fatalf("later=%v preview=%+v source=%+v", later, preview, samples)
		}
	}
}

func TestIssuesSurviveFullDirectorySamplesAndLaterReports(t *testing.T) {
	const link, denied = catalog.SourceOmissionSymbolicLink, catalog.SourceOmissionAccessDenied
	links := []catalog.SourceOmission{{Name: "link-1", Reason: link}, {Name: "link-2", Reason: link}}
	blocked := []catalog.SourceOmission{{Name: "contracts", Reason: denied}, {Name: "finance", Reason: denied}}
	for _, split := range []bool{false, true} {
		controller := NewController()
		first := catalog.SourceOmissions{
			Directory: catalog.DirectoryID{1}, Count: catalog.MaxDirectoryOmissionSamples,
			ReasonCounts: catalog.SourceOmissionCounts{link: catalog.MaxDirectoryOmissionSamples},
			Issues:       links,
		}
		if split {
			controller.RecordSourceOmissions(first)
			first = catalog.SourceOmissions{Directory: catalog.DirectoryID{2}, ReasonCounts: catalog.SourceOmissionCounts{}}
		}
		first.Count += 2
		first.ReasonCounts[denied] = 2
		first.Issues = append(first.Issues, blocked...)
		first.Samples = []catalog.SourceOmission{blocked[0]}
		controller.RecordSourceOmissions(first)
		controller.RecordSourceOmissions(catalog.SourceOmissions{
			Directory: catalog.DirectoryID{3}, Count: 1, ReasonCounts: catalog.SourceOmissionCounts{denied: 1},
			Issues: []catalog.SourceOmission{{Name: "a-later", Reason: denied}},
		})
		summary, _ := controller.SourceOmissions()
		if summary.Count != catalog.MaxDirectoryOmissionSamples+3 || summary.ReasonCounts[denied] != 3 ||
			len(summary.Issues) != 4 || summary.Issues[2].SourceOmission != blocked[0] || summary.Issues[3].SourceOmission != blocked[1] {
			t.Fatalf("split=%t summary=%+v", split, summary)
		}
	}
}

func TestOmissionCountsIncludeUnsampledItemsAndFreezeWithIssues(t *testing.T) {
	c := NewController()
	const denied = catalog.SourceOmissionAccessDenied
	const link = catalog.SourceOmissionSymbolicLink
	first := catalog.SourceOmissions{
		Directory: catalog.DirectoryID{1}, Count: 120,
		ReasonCounts: catalog.SourceOmissionCounts{link: 118, denied: 2},
		Issues:       []catalog.SourceOmission{{Name: "photos", Reason: denied}},
	}
	c.RecordSourceOmissions(first)
	c.RecordSourceOmissions(first)
	first.ReasonCounts[denied] = 0
	before, _ := c.SourceOmissions()
	before.ReasonCounts[link] = 0
	before.Issues[0].Name = "mutated"
	c.RecordSourceOmissions(catalog.SourceOmissions{
		Directory: catalog.DirectoryID{2}, Count: 17,
		ReasonCounts: catalog.SourceOmissionCounts{denied: 17},
	})
	c.finish(nil)
	got, ok := c.SourceOmissions()
	if !ok || got.Count != 137 || got.ReasonCounts[link] != 118 || got.ReasonCounts[denied] != 19 ||
		len(got.Issues) != 1 || got.Issues[0].Name != "photos" {
		t.Fatalf("terminal omissions = %+v", got)
	}
}

func TestShareIssueLimitAppliesPerReasonAcrossDirectories(t *testing.T) {
	reasons := []catalog.SourceOmissionReason{
		catalog.SourceOmissionSymbolicLink, catalog.SourceOmissionReparsePoint,
		catalog.SourceOmissionCloudPlaceholder, catalog.SourceOmissionSpecialFile,
		catalog.SourceOmissionName, catalog.SourceOmissionNameCollision,
		catalog.SourceOmissionPathTooDeep, catalog.SourceOmissionPathTooLong,
		catalog.SourceOmissionNativePathTooLong, catalog.SourceOmissionAccessDenied,
	}
	controller := NewController()
	var total uint64
	for i, reason := range reasons {
		for j := range catalog.MaxIssuesPerReason + 1 {
			issue := catalog.SourceOmission{Name: "item", Reason: reason}
			if reason == catalog.SourceOmissionNameCollision {
				issue = catalog.NewSiblingCollisionOmission("Item", "item")
			}
			id := catalog.DirectoryID{byte(i + 1), byte(j + 1)}
			controller.RecordSourceOmissions(catalog.SourceOmissions{
				Directory: id, Count: issue.EntryCount(),
				ReasonCounts: catalog.SourceOmissionCounts{reason: issue.EntryCount()},
				Issues:       []catalog.SourceOmission{issue},
			})
			total += issue.EntryCount()
		}
	}
	summary, _ := controller.SourceOmissions()
	if summary.Count != total || len(summary.Issues) != len(reasons)*catalog.MaxIssuesPerReason {
		t.Fatalf("share incorrectly truncated to the directory budget: %+v", summary)
	}
	for index, issue := range summary.Issues {
		want := catalog.DirectoryID{byte(index/catalog.MaxIssuesPerReason + 1), byte(index%catalog.MaxIssuesPerReason + 1)}
		if issue.Directory != want {
			t.Fatalf("issue %d from %v, want %v", index, issue.Directory, want)
		}
	}
}

func TestOmissionTotalsSaturateIndependently(t *testing.T) {
	const reason = catalog.SourceOmissionCloudPlaceholder
	const limit = ^uint64(0)
	c := NewController()
	for _, count := range []uint64{limit - 1, 2} {
		c.RecordSourceOmissions(catalog.SourceOmissions{
			Count: count, ReasonCounts: catalog.SourceOmissionCounts{reason: count},
		})
	}
	got, _ := c.SourceOmissions()
	if got.Count != limit || got.ReasonCounts[reason] != limit {
		t.Fatalf("wrapped omission counts: %+v", got)
	}
}
