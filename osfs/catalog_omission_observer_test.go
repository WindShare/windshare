package osfs

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/windshare/windshare/core/catalog"
	diag "github.com/windshare/windshare/core/diagnostics"
)

func TestStableScanReportsBoundedOmissionsWithoutDiagnostics(t *testing.T) {
	root := t.TempDir()
	const omitted = catalog.MaxDirectoryOmissionSamples + 3
	for index := range omitted {
		name := fmt.Sprintf("omitted-%02d\u200b", index)
		if err := os.MkdirAll(filepath.Join(root, name, "unscanned-subtree"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "readable.txt"), []byte("kept"), 0o600); err != nil {
		t.Fatal(err)
	}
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
	request := catalog.ScanRequest{
		Directory: source.SelectedRoots()[0], AttemptID: catalog.ScanAttemptID{2},
		Generation: catalog.DirectoryGeneration{3}, Work: &countingScanWork{},
		Children: &collectingScanChildren{},
	}
	result, err := source.ScanDirectory(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	result.PublishOmissions(0, nil)
	if result.OmittedCount != omitted || len(reports) != 1 {
		t.Fatalf("result=%+v reports=%+v err=%v", result, reports, err)
	}
	report := reports[0]
	directory, _ := request.Directory.DirectoryID()
	if len(report.Issues) != catalog.MaxIssuesPerReason || report.Issues[0].Name == report.Issues[1].Name {
		t.Fatalf("unexpected independent issues: %+v", report.Issues)
	}
	if report.Directory != directory || report.Attempt != request.AttemptID || report.Generation != request.Generation ||
		report.DirectoryPath != root || report.Parents.Ancestor(0) != filepath.Base(root) || report.Count != omitted || len(report.Samples) != catalog.MaxDirectoryOmissionSamples {
		t.Fatalf("omission report lost source identity or bounded accounting: %+v", report)
	}
	seen := map[string]bool{}
	for _, sample := range report.Samples {
		if sample.Reason != catalog.SourceOmissionName || !strings.Contains(sample.Detail, "U+200B") || seen[sample.Name] {
			t.Fatalf("invalid sample: %+v", sample)
		}
		if _, err := os.Stat(filepath.Join(report.DirectoryPath, sample.Name)); err != nil {
			t.Fatalf("sample cannot locate its omitted source: %v", err)
		}
		seen[sample.Name] = true
	}
	if request.Work.(*countingScanWork).units != omitted+1 {
		t.Fatal("scan traversed an omitted directory")
	}

	reports = nil
	request.Children = &mutatingScanChildren{root: root}
	if _, err := source.ScanDirectory(t.Context(), request); !errors.Is(err, catalog.ErrDirectoryStale) {
		t.Fatalf("mutated directory scan=%v", err)
	}
	if len(reports) != 0 {
		t.Fatal("failed stability check published a definitive omission summary")
	}

	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := source.ScanDirectory(cancelled, request); !errors.Is(err, context.Canceled) || len(reports) != 0 {
		t.Fatalf("cancelled scan published an omission summary: %v", err)
	}
}

func TestNestedScanSeparatesLocalPathFromShareRelativeParents(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "team", "Q1")
	if err := os.MkdirAll(filepath.Join(dir, "skip\u200b"), 0o700); err != nil {
		t.Fatal(err)
	}
	source, selected := selectedDirectorySource(t, root, 41)
	team := discoverChildDirectoryRecord(t, source, selected, "team")
	quarter := discoverChildDirectoryRecord(t, source, team, "Q1")
	var report catalog.SourceOmissions
	source.omissions = catalog.SourceOmissionObserverFunc(func(value catalog.SourceOmissions) { report = value })
	result, err := source.ScanDirectory(t.Context(), catalog.ScanRequest{
		Directory: quarter, Work: &countingScanWork{}, Children: &collectingScanChildren{},
	})
	if err != nil {
		t.Fatal(err)
	}
	result.PublishOmissions(0, nil)
	parents := report.Parents
	if report.DirectoryPath != dir || parents.Depth() != 3 || parents.Ancestor(2) != filepath.Base(root) ||
		parents.Ancestor(1) != "team" || parents.Ancestor(0) != "Q1" {
		t.Fatalf("omission report lost directory context: %+v", report)
	}
}

func TestDirectoryIssuesIndependentOfNameOrderedSampleBudget(t *testing.T) {
	const link, denied = catalog.SourceOmissionSymbolicLink, catalog.SourceOmissionAccessDenied
	root := t.TempDir()
	source, directory := selectedDirectorySource(t, root, 41)
	var report catalog.SourceOmissions
	source.omissions = catalog.SourceOmissionObserverFunc(func(value catalog.SourceOmissions) {
		report = value
	})
	var result catalogOmissions
	for i := range catalog.MaxDirectoryOmissionSamples {
		result.recordChild(catalog.SourceOmission{Name: fmt.Sprintf("a-link-%02d", i), Reason: link}, sourceEntryAudit{})
	}
	for _, name := range []string{"z-contracts", "z-finance", "y-later"} {
		result.recordChild(catalog.SourceOmission{Name: name, Reason: denied}, sourceEntryAudit{})
	}
	request := catalog.ScanRequest{Directory: directory}
	source.newScanOmissionReporter(request, sourceLocation{}, root, result).ReportScanOmissions(0, nil)
	if report.Count != catalog.MaxDirectoryOmissionSamples+3 || report.ReasonCounts[denied] != 3 ||
		len(report.Samples) != catalog.MaxDirectoryOmissionSamples || report.Samples[len(report.Samples)-1].Name != "y-later" {
		t.Fatalf("unexpected directory statistics or samples: %+v", report)
	}
	if len(report.Issues) != 4 || report.Issues[2].Name != "z-contracts" || report.Issues[3].Name != "z-finance" {
		t.Fatalf("directory samples displaced earlier issues: %+v", report.Issues)
	}
}

func TestLateConflictGroupsReachIssuesBeforeDirectorySampling(t *testing.T) {
	stream, err := diag.NewStream(catalog.MaxDirectoryOmissionSamples+1, nil)
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	source, directory := selectedDirectorySource(t, root, 41)
	source.diagnostics = stream.Sink()
	var report catalog.SourceOmissions
	source.omissions = catalog.SourceOmissionObserverFunc(func(value catalog.SourceOmissions) { report = value })
	var result catalogOmissions
	for i := range catalog.MaxDirectoryOmissionSamples {
		result.recordChild(catalog.SourceOmission{Name: fmt.Sprintf("a-link-%02d", i), Reason: catalog.SourceOmissionSymbolicLink}, sourceEntryAudit{})
	}
	groups := []catalog.SourceOmission{
		catalog.NewSiblingCollisionOmission("Docs", "docs", "DOCS"),
		catalog.NewSiblingCollisionOmission("File", "file"),
		catalog.NewSiblingCollisionOmission("Notes", "notes"),
	}
	request := catalog.ScanRequest{Directory: directory}
	reporter := source.newScanOmissionReporter(request, sourceLocation{}, root, result)
	const collisionEntries = 3 + 2 + 2
	reporter.ReportScanOmissions(collisionEntries, groups)
	reporter.ReportScanOmissions(collisionEntries, groups)
	if dropped := stream.Close().CapacityDropped; dropped != 0 {
		t.Fatalf("omission trace exceeded one directory's sample and summary budget by %d records", dropped)
	}
	wantReasons := catalog.SourceOmissionCounts{
		catalog.SourceOmissionSymbolicLink:  catalog.MaxDirectoryOmissionSamples,
		catalog.SourceOmissionNameCollision: collisionEntries,
	}
	if report.Count != catalog.MaxDirectoryOmissionSamples+collisionEntries || !maps.Equal(report.ReasonCounts, wantReasons) ||
		len(report.Samples) != catalog.MaxDirectoryOmissionSamples || report.Samples[len(report.Samples)-1] != groups[0] ||
		len(report.Issues) != 4 || report.Issues[2] != groups[0] || report.Issues[3] != groups[1] {
		t.Fatalf("group feedback = %+v", report)
	}

	t.Run("trace distinguishes entries from samples and retained issues", func(t *testing.T) {
		var samples int
		var summary diag.Value
		for record := range stream.Records() {
			switch record.Name() {
			case "catalog_source_omission":
				samples++
			case "catalog_source_omission_summary":
				summary = record.Payload()
			}
		}
		if samples != len(report.Samples) || !summary.Present() {
			t.Fatalf("trace samples = %d, summary = %v", samples, summary)
		}
		// The three-way conflict displaces one link. Both later pairs remain unsampled.
		const sampledEntries = catalog.MaxDirectoryOmissionSamples - 1 + 3
		if summary.Get("omitted_entries").Uint() != report.Count ||
			summary.Get("sampled_entries").Uint() != sampledEntries ||
			summary.Get("unsampled_entries").Uint() != report.Count-sampledEntries ||
			summary.Get("retained_issues").Uint() != uint64(len(report.Issues)) {
			t.Fatalf("mixed omission accounting = %v", summary)
		}
		reasons := make(catalog.SourceOmissionCounts)
		for _, entry := range summary.Get("reason_counts").Elements() {
			reasons[catalog.SourceOmissionReason(entry.Get("reason").Text())] = entry.Get("count").Uint()
		}
		if !maps.Equal(reasons, wantReasons) {
			t.Fatalf("trace reason counts = %v, want %v", reasons, wantReasons)
		}
	})
}
