package osfs

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"sync"

	"github.com/windshare/windshare/core/catalog"
	diag "github.com/windshare/windshare/core/diagnostics"
)

type sampledOmission struct {
	omission catalog.SourceOmission
	audit    sourceEntryAudit
}

type catalogOmissions struct {
	count   uint64
	samples []catalog.SourceOmission
	audits  []sourceEntryAudit
}

// retainSample keeps the MaxSourceOmissionSamples omitted children whose names
// sort first, so the listed examples and which items they show follow the names
// rather than the order the filesystem happens to return directory entries in.
// Entries are compared by the portable sibling key (case- and form-insensitive,
// the same key that decides name collisions), then by raw name and reason, so
// colliding siblings stay next to each other and equal names (possible only for
// repeated directory records) still order deterministically.
func (result *catalogOmissions) retainSample(omission catalog.SourceOmission, audit sourceEntryAudit) {
	index, _ := slices.BinarySearchFunc(result.samples, omission, compareSourceOmissions)
	if index >= catalog.MaxSourceOmissionSamples {
		return
	}
	if len(result.samples) < catalog.MaxSourceOmissionSamples {
		result.samples = append(result.samples, catalog.SourceOmission{})
		result.audits = append(result.audits, sourceEntryAudit{})
	}
	copy(result.samples[index+1:], result.samples[index:len(result.samples)-1])
	copy(result.audits[index+1:], result.audits[index:len(result.audits)-1])
	result.samples[index] = omission
	result.audits[index] = audit
}

func compareSourceOmissions(left, right catalog.SourceOmission) int {
	if order := cmp.Compare(catalog.SiblingNameKey(left.Name), catalog.SiblingNameKey(right.Name)); order != 0 {
		return order
	}
	if order := cmp.Compare(left.Name, right.Name); order != 0 {
		return order
	}
	return cmp.Compare(left.Reason, right.Reason)
}

// A denied child must not hide readable siblings. Permission fixes take effect
// in a new share because committed directory generations are immutable.
func classifyChildAccessError(name string, err error) (catalog.SourceOmission, error) {
	if errors.Is(err, fs.ErrPermission) {
		return catalog.SourceOmission{Name: name, Reason: catalog.SourceOmissionAccessDenied}, nil
	}
	return catalog.SourceOmission{}, catalog.NewTransientScanError(err, 0)
}

func (source *SelectedCatalogSource) newScanOmissionReporter(
	request catalog.ScanRequest,
	parent sourceLocation,
	directoryPath string,
	initial catalogOmissions,
) catalog.ScanOmissionReporter {
	if source.omissions == nil && !source.diagnostics.Enabled() {
		return nil
	}
	var once sync.Once
	return catalog.ScanOmissionReporterFunc(func(additionalCount uint64, additionalSamples []catalog.SourceOmission) {
		once.Do(func() {
			totalCount := initial.count + additionalCount
			if totalCount == 0 {
				return
			}
			merged := make([]sampledOmission, 0, len(initial.samples)+len(additionalSamples))
			for index, sample := range initial.samples {
				var audit sourceEntryAudit
				if index < len(initial.audits) {
					audit = initial.audits[index]
				}
				merged = append(merged, sampledOmission{omission: sample, audit: audit})
			}
			for _, sample := range additionalSamples {
				merged = append(merged, sampledOmission{omission: sample})
			}
			// Both inputs are bounded and ordered by name, but they come from different
			// stages (enumeration and sibling admission), so merge them into one name
			// order before keeping the first MaxSourceOmissionSamples.
			slices.SortStableFunc(merged, func(left, right sampledOmission) int {
				return compareSourceOmissions(left.omission, right.omission)
			})
			merged = merged[:min(len(merged), catalog.MaxSourceOmissionSamples)]
			samples := make([]catalog.SourceOmission, 0, len(merged))
			for _, item := range merged {
				samples = append(samples, item.omission)
			}
			for index, item := range merged {
				sample, audit := item.omission, item.audit
				source.traceCatalogOmission(request, parent, sample, audit, uint64(index+1))
			}
			source.traceCatalogOmissionSummary(request, totalCount)
			source.observeCatalogOmissions(request, directoryPath, catalogOmissions{
				count:   totalCount,
				samples: samples,
			})
		})
	})
}

func (source *SelectedCatalogSource) observeCatalogOmissions(request catalog.ScanRequest, path string, result catalogOmissions) {
	if source.omissions == nil || result.count == 0 {
		return
	}
	directory, _ := request.Directory.DirectoryID()
	source.omissions.ObserveSourceOmissions(catalog.SourceOmissions{
		Directory: directory, Generation: request.Generation, Attempt: request.AttemptID,
		DirectoryPath: path, Count: result.count, Samples: result.samples,
	})
}

func catalogScanCorrelation(request catalog.ScanRequest) diag.Fields {
	directory, _ := request.Directory.DirectoryID()
	return diag.Fields{
		"directory_id":    diag.Identity(directory.Bytes()),
		"generation_id":   diag.Identity(request.Generation.Bytes()),
		"scan_attempt_id": diag.Identity(request.AttemptID.Bytes()),
	}
}

func (source *SelectedCatalogSource) traceCatalogOmission(
	request catalog.ScanRequest, parent sourceLocation, omission catalog.SourceOmission, audit sourceEntryAudit, count uint64,
) {
	if !source.diagnostics.Enabled() || count > catalog.MaxSourceOmissionSamples {
		return
	}
	fields := diag.Fields{
		"root_slot":     diag.Uint(uint64(parent.RootSlot())),
		"relative_path": diag.Text(filepath.ToSlash(filepath.Join(parent.RelativePath(), omission.Name))),
		"reason":        diag.Text(string(omission.Reason)),
		"detail":        diag.Text(omission.Detail),
	}
	addPolicyAuditFields(fields, omission.Reason, audit)
	source.diagnostics.Emit(diag.New("catalog_source_omission", fields).Correlate(catalogScanCorrelation(request)))
}

func populateAuditFields(fields diag.Fields, audit sourceEntryAudit) {
	if audit.hasWindowsAudit() {
		fields["attributes"] = diag.Text(fmt.Sprintf("0x%08x", audit.attributes))
		fields["reparse_tag"] = diag.Text(fmt.Sprintf("0x%08x", audit.reparseTag))
		if audit.hasCloudState {
			fields["placeholder_state"] = diag.Text(fmt.Sprintf("0x%08x", audit.placeholderState))
		}
	}
	if audit.bsdFlags != 0 {
		fields["bsd_flags"] = diag.Text(fmt.Sprintf("0x%08x", audit.bsdFlags))
	}
	if audit.icloudStub {
		fields["icloud_stub"] = diag.Bool(true)
	}
}

func addPolicyAuditFields(fields diag.Fields, reason catalog.SourceOmissionReason, audit sourceEntryAudit) {
	if !audit.present() {
		return
	}
	var decision string
	switch reason {
	case catalog.SourceOmissionCloudPlaceholder:
		decision = "cloud_placeholder"
	case catalog.SourceOmissionReparsePoint:
		decision = "rejected_reparse"
	default:
		return
	}
	fields["decision"] = diag.Text(decision)
	populateAuditFields(fields, audit)
}

func (source *SelectedCatalogSource) traceSelectedRootPolicy(slot RootSlot, decision string, audit sourceEntryAudit) {
	if !source.diagnostics.Enabled() || !audit.present() {
		return
	}
	fields := diag.Fields{
		"root_slot": diag.Uint(uint64(slot)),
		"decision":  diag.Text(decision),
	}
	populateAuditFields(fields, audit)
	source.diagnostics.Emit(diag.New("catalog_source_policy", fields))
}

func (source *SelectedCatalogSource) traceSelectedRootLink(slot RootSlot, audit sourceEntryAudit) {
	if !source.diagnostics.Enabled() {
		return
	}
	fields := diag.Fields{
		"root_slot": diag.Uint(uint64(slot)),
		"decision":  diag.Text("resolved_selected_link"),
	}
	if audit.present() {
		populateAuditFields(fields, audit)
	}
	source.diagnostics.Emit(diag.New("catalog_source_policy", fields))
}

func (source *SelectedCatalogSource) traceDirectoryEviction(request catalog.ScanRequest, locator sourceLocation, cause error) {
	if !source.diagnostics.Enabled() || !errors.Is(cause, errSourceCloudPlaceholder) {
		return
	}
	source.diagnostics.Emit(diag.New("catalog_source_policy", diag.Fields{
		"root_slot":     diag.Uint(uint64(locator.RootSlot())),
		"relative_path": diag.Text(locator.RelativePath()),
		"decision":      diag.Text("directory_stale"),
		"reason":        diag.Text(string(catalog.SourceOmissionCloudPlaceholder)),
	}).Correlate(catalogScanCorrelation(request)))
}

func (source *SelectedCatalogSource) traceChildTraversalProbeDeferred(
	request catalog.ScanRequest, parent sourceLocation, name string, err error,
) {
	if !source.diagnostics.Enabled() || err == nil {
		return
	}
	fields := diag.Fields{
		"root_slot":     diag.Uint(uint64(parent.RootSlot())),
		"relative_path": diag.Text(filepath.ToSlash(filepath.Join(parent.RelativePath(), name))),
		"decision":      diag.Text("traversal_probe_deferred"),
		"cause":         diag.Text(diagnosticErrorCause(err)),
	}
	record := diag.New("catalog_source_policy", fields)
	directory, _ := request.Directory.DirectoryID()
	if !directory.IsZero() || !request.AttemptID.IsZero() || !request.Generation.IsZero() {
		record = record.Correlate(catalogScanCorrelation(request))
	}
	source.diagnostics.Emit(record)
}

// diagnosticErrorCause strips native host paths wrapped inside fs.PathError so
// diagnostic traces retain the underlying OS cause without leaking host layout.
func diagnosticErrorCause(err error) string {
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) && pathErr.Err != nil {
		return pathErr.Err.Error()
	}
	return err.Error()
}

func (source *SelectedCatalogSource) traceCatalogOmissionSummary(request catalog.ScanRequest, count uint64) {
	if count == 0 || !source.diagnostics.Enabled() {
		return
	}
	samples := min(count, catalog.MaxSourceOmissionSamples)
	source.diagnostics.Emit(diag.New("catalog_source_omission_summary", diag.Fields{
		"omitted_entries": diag.Uint(count), "sampled_entries": diag.Uint(samples),
		"unsampled_entries": diag.Uint(count - samples),
	}).Correlate(catalogScanCorrelation(request)))
}
