package osfs

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/content"
	diag "github.com/windshare/windshare/core/diagnostics"
)

func TestDarwinSourceRequiresEvidenceBeforeRejectingAFile(t *testing.T) {
	const candidate = ".report.pdf.icloud"
	for _, tc := range []struct {
		name      string
		kind      sourceEntryKind
		flags     uint32
		metadata  darwinCloudMetadata
		probeErr  error
		want      sourceEntryKind
		wantProbe bool
		wantAudit sourceEntryAudit
	}{
		{name: candidate, kind: sourceEntryRegularFile, want: sourceEntryRegularFile, wantProbe: true},
		{name: candidate, kind: sourceEntryRegularFile, metadata: darwinCloudMetadata{hasItemName: true}, want: sourceEntryCloudPlaceholder, wantProbe: true, wantAudit: sourceEntryAudit{icloudStub: true}},
		{name: candidate, kind: sourceEntryRegularFile, probeErr: fs.ErrPermission, wantProbe: true},
		{name: candidate, kind: sourceEntryRegularFile, metadata: darwinCloudMetadata{flags: darwinSFDataless}, want: sourceEntryCloudPlaceholder, wantProbe: true, wantAudit: sourceEntryAudit{bsdFlags: darwinSFDataless}},
		{name: candidate, kind: sourceEntryRegularFile, flags: darwinSFDataless, want: sourceEntryCloudPlaceholder, wantAudit: sourceEntryAudit{bsdFlags: darwinSFDataless}},
		{name: "CloudFolder", kind: sourceEntryDirectory, flags: darwinSFDataless, want: sourceEntryCloudPlaceholder, wantAudit: sourceEntryAudit{bsdFlags: darwinSFDataless}},
		{name: candidate, kind: sourceEntryDirectory, want: sourceEntryDirectory},
		{name: candidate, kind: sourceEntrySymbolicLink, flags: darwinSFDataless, want: sourceEntrySymbolicLink},
		{name: "report.pdf", kind: sourceEntryRegularFile, want: sourceEntryRegularFile},
	} {
		probed := false
		kind, audit, err := classifyDarwinSource(tc.kind, tc.name, tc.flags, func() (darwinCloudMetadata, error) {
			probed = true
			return tc.metadata, tc.probeErr
		})
		if kind != tc.want || audit != tc.wantAudit || !errors.Is(err, tc.probeErr) || probed != tc.wantProbe {
			t.Errorf("case %+v: got kind=%v audit=%+v err=%v probed=%v", tc, kind, audit, err, probed)
		}
	}
}

func TestDarwinScanChecksPublishedDirectoriesBeforeOpen(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join("a", "b", "c")
	if err := os.MkdirAll(filepath.Join(root, path), 0o700); err != nil {
		t.Fatal(err)
	}
	authority, err := os.OpenRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	defer authority.Close()

	for _, tc := range []struct {
		name, path, evicted string
		wantChecks          []string
	}{
		{"selected root", ".", ".", []string{"."}},
		{"ancestor", path, "b", []string{"a", "b"}},
		{"leaf", path, "c", []string{"a", "b", "c"}},
		{"local", path, "", []string{"a", "b", "c"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var checks []string
			var parents []*os.Root
			inspect := func(parent *os.Root, name string) (sourceEntryKind, error) {
				if info, err := parent.Lstat(name); err != nil || !info.IsDir() {
					t.Fatalf("inspect %q from %q: %v", name, parent.Name(), err)
				}
				checks = append(checks, name)
				parents = append(parents, parent)
				var flags uint32
				if name == tc.evicted {
					flags = darwinSFDataless
				}
				kind, _, err := classifyDarwinSource(sourceEntryDirectory, name, flags, nil)
				return kind, err
			}
			opened := false
			dir, err := walkLocalDirectory(authority, tc.path, inspect, func(parent *os.Root, name string) (*os.Root, error) {
				opened = true
				return parent.OpenRoot(name)
			})
			if dir != nil {
				defer dir.Close()
			}
			if !slices.Equal(checks, tc.wantChecks) {
				t.Fatalf("inspected %v, want %v", checks, tc.wantChecks)
			}
			for _, parent := range parents[1:] {
				if _, err := parent.Stat("."); !errors.Is(err, fs.ErrClosed) {
					t.Fatalf("intermediate directory still open: %v", err)
				}
			}
			if tc.evicted != "" {
				if opened || dir != nil || !errors.Is(err, errSourceCloudPlaceholder) {
					t.Fatalf("evicted path opened=%v, directory=%v, err=%v", opened, dir, err)
				}
				if classified := classifyDirectoryOpenError(authority, tc.path, err); !errors.Is(classified, catalog.ErrDirectoryStale) {
					t.Fatalf("eviction after publication = %v, want stale", classified)
				}
				return
			}
			if err != nil || dir == nil {
				t.Fatalf("local path open failed: %v", err)
			}
			if _, err := dir.Stat("."); err != nil {
				t.Fatalf("returned directory is not usable: %v", err)
			}
		})
	}
}

// The simulated eviction is independent of APFS, so every host can verify that
// neither metadata inspection nor revalidation walks through a dataless directory.
func TestDarwinRevisionChecksAncestorsBeforeFileAccess(t *testing.T) {
	base := t.TempDir()
	if err := os.MkdirAll(filepath.Join(base, "a", "b"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "a", "b", "report.pdf"), []byte("local"), 0o600); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(base)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	for _, tc := range []struct {
		name              string
		failAt            int
		kind              sourceEntryKind
		probeErr, wantErr error
		wantChecks        []string
	}{
		{"ancestor evicted", 1, sourceEntryCloudPlaceholder, nil, content.ErrRevisionStale, []string{"a"}},
		{"parent evicted", 2, sourceEntryCloudPlaceholder, nil, content.ErrRevisionStale, []string{"a", "b"}},
		{"link substituted", 2, sourceEntrySymbolicLink, nil, content.ErrRevisionStale, []string{"a", "b"}},
		{"unavailable metadata", 1, 0, fs.ErrClosed, fs.ErrClosed, []string{"a"}},
		{"access denied", 2, 0, fs.ErrPermission, fs.ErrPermission, []string{"a", "b"}},
		{"evicted on recheck", 4, sourceEntryCloudPlaceholder, nil, content.ErrRevisionStale, []string{"a", "b", "report.pdf", "a"}},
		{"local", 0, 0, nil, nil, []string{"a", "b", "report.pdf", "a", "b", "report.pdf"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var checks []string
			var parents []*os.Root
			lookup := revisionLookup{
				inspectDirectory: func(parent *os.Root, name string) (sourceEntryKind, error) {
					checks = append(checks, name)
					if len(checks) == tc.failAt {
						return tc.kind, tc.probeErr
					}
					return inspectRootSegmentKind(parent, name)
				},
				inspectFile: func(parent *os.Root, name string) (sourceObjectIdentity, bool, error) {
					checks = append(checks, name)
					parents = append(parents, parent)
					return inspectRevisionTestFile(parent, name)
				},
			}
			locator := sourceLocation{path: "a/b/report.pdf"}
			opened, err := lookup.open(root, locator.path)
			if err != nil {
				err = (&RootedRevisionSource{}).revisionOpenError(catalog.FileID{1}, locator, err)
				if errors.Is(err, errSourceCloudPlaceholder) {
					t.Fatal("published revision reported a selection-time placeholder")
				}
			}
			if opened.file != nil {
				defer opened.file.Close()
			}
			if !errors.Is(err, tc.wantErr) || (opened.file != nil) != (tc.wantErr == nil) {
				t.Fatalf("open = (%v, %v), want %v", opened.file, err, tc.wantErr)
			}
			if !slices.Equal(checks, tc.wantChecks) {
				t.Fatalf("inspected %v, want %v", checks, tc.wantChecks)
			}
			for _, parent := range parents {
				if _, err := parent.Stat("."); !errors.Is(err, fs.ErrClosed) {
					t.Fatalf("revision parent still open: %v", err)
				}
			}
			if tc.probeErr != nil && (errors.Is(err, content.ErrRevisionStale) || content.RevisionComparisonOf(err) != content.RevisionComparisonUnavailable) {
				t.Fatalf("unavailable metadata reported as drift: %v", err)
			}
		})
	}
}

// Give the injected Darwin walk a leaf inspector anchored at the actual parent,
// including on Windows where inspectors hold private handles indexed by slot.
func inspectRevisionTestFile(parent *os.Root, name string) (sourceObjectIdentity, bool, error) {
	inspector, err := newRootInspector([]*os.Root{parent})
	if err != nil {
		return sourceObjectIdentity{}, false, err
	}
	defer inspector.Close()
	return inspector.inspectRelativeRegularFile(parent, 0, name)
}

func TestDarwinRevisionOpensPinnedParentAndRechecksOriginalPath(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "docs")
	makeFile := func() {
		t.Helper()
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "item"), []byte("same size"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	makeFile()
	root, err := os.OpenRoot(base)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	replaced := false
	lookup := revisionLookup{
		inspectDirectory: inspectRootSegmentKind,
		inspectFile: func(parent *os.Root, name string) (sourceObjectIdentity, bool, error) {
			id, regular, err := inspectRevisionTestFile(parent, name)
			if !replaced {
				replaced = true
				if err := os.Rename(dir, filepath.Join(base, "moved")); err != nil {
					t.Fatal(err)
				}
				makeFile()
			}
			return id, regular, err
		},
	}
	result, err := lookup.open(root, "docs/item")
	if err != nil {
		t.Fatal(err)
	}
	defer result.file.Close()
	opened, err := inspectOpenedSourceHandle(result.file)
	if err != nil {
		t.Fatal(err)
	}
	if !result.before.sameObject(opened.identity) || result.after.sameObject(opened.identity) {
		t.Fatal("expected the original handle and a different identity on reinspection")
	}
}

func TestDarwinCloudPlaceholderClassifiers(t *testing.T) {
	for _, tc := range []struct {
		name string
		want bool
	}{
		{name: ".report.pdf.icloud", want: true},
		{name: "..hidden.icloud", want: true},
		{name: ".a.icloud", want: true},
		{name: ".icloud", want: false},
		{name: "notes.icloud", want: false},
		{name: "report.pdf", want: false},
		{name: ".", want: false},
		{name: "", want: false},
	} {
		if got := isDarwinICloudStubName(tc.name); got != tc.want {
			t.Errorf("isDarwinICloudStubName(%q) = %v, want %v", tc.name, got, tc.want)
		}
	}

	for _, tc := range []struct {
		flags uint32
		want  bool
	}{
		{flags: darwinSFDataless, want: true},
		{flags: darwinSFDataless | 0x00000001, want: true},
		{flags: 0, want: false},
		{flags: 0x00000002, want: false},
	} {
		if got := isDarwinDatalessFlags(tc.flags); got != tc.want {
			t.Errorf("isDarwinDatalessFlags(%#x) = %v, want %v", tc.flags, got, tc.want)
		}
	}

	fields := diag.Fields{}
	addPolicyAuditFields(fields, catalog.SourceOmissionCloudPlaceholder, sourceEntryAudit{bsdFlags: darwinSFDataless})
	if fields["bsd_flags"].Text() != "0x40000000" || fields["decision"].Text() != "cloud_placeholder" {
		t.Fatalf("darwin audit fields = %+v, want bsd_flags=0x40000000 decision=cloud_placeholder", fields)
	}
	if fields["icloud_stub"].Present() {
		t.Fatalf("dataless audit fields must not emit icloud_stub: %+v", fields)
	}
	if _, hasWinAttr := fields["attributes"]; hasWinAttr {
		t.Fatalf("darwin audit fields must not emit Windows attributes: %+v", fields)
	}
	if _, hasWinTag := fields["reparse_tag"]; hasWinTag {
		t.Fatalf("darwin audit fields must not emit Windows reparse_tag: %+v", fields)
	}

	stubFields := diag.Fields{}
	addPolicyAuditFields(stubFields, catalog.SourceOmissionCloudPlaceholder, sourceEntryAudit{icloudStub: true})
	if stubFields["decision"].Text() != "cloud_placeholder" || !stubFields["icloud_stub"].Bool() {
		t.Fatalf("icloud stub audit fields = %+v, want decision=cloud_placeholder icloud_stub=true", stubFields)
	}
	if stubFields["bsd_flags"].Present() || stubFields["attributes"].Present() || stubFields["reparse_tag"].Present() {
		t.Fatalf("icloud stub audit fields must not emit bsd_flags or Windows fields: %+v", stubFields)
	}

	stream, err := diag.NewStream(8, nil)
	if err != nil {
		t.Fatal(err)
	}
	source := &SelectedCatalogSource{diagnostics: stream.Sink()}
	source.traceSelectedRootPolicy(0, "cloud_placeholder", sourceEntryAudit{})
	source.traceSelectedRootPolicy(1, "cloud_placeholder", sourceEntryAudit{bsdFlags: darwinSFDataless})
	source.traceSelectedRootPolicy(2, "cloud_placeholder", sourceEntryAudit{icloudStub: true})
	stream.Close()

	var policyRecords []diag.Record
	for record := range stream.Records() {
		if record.Name() == "catalog_source_policy" {
			policyRecords = append(policyRecords, record)
		}
	}
	if len(policyRecords) != 2 {
		t.Fatalf("catalog_source_policy record count = %d, want 2 (dataless and icloud stub)", len(policyRecords))
	}
	if policyRecords[0].Payload().Get("root_slot").Uint() != 1 ||
		policyRecords[0].Payload().Get("decision").Text() != "cloud_placeholder" ||
		policyRecords[0].Payload().Get("bsd_flags").Text() != "0x40000000" ||
		policyRecords[0].Payload().Get("icloud_stub").Present() {
		t.Fatalf("dataless policy record = %+v", policyRecords[0])
	}
	if policyRecords[1].Payload().Get("root_slot").Uint() != 2 ||
		policyRecords[1].Payload().Get("decision").Text() != "cloud_placeholder" ||
		!policyRecords[1].Payload().Get("icloud_stub").Bool() ||
		policyRecords[1].Payload().Get("bsd_flags").Present() {
		t.Fatalf("icloud stub policy record = %+v", policyRecords[1])
	}
}
