package osfs

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
	"sync"

	"github.com/windshare/windshare/core/catalog"
	diag "github.com/windshare/windshare/core/diagnostics"
)

type catalogOmissions struct {
	count   uint64
	reasons catalog.SourceOmissionCounts
	samples catalog.DirectoryOmissionSamples[sourceEntryAudit]
	issues  []catalog.SourceOmission
}

func (result *catalogOmissions) countReason(reason catalog.SourceOmissionReason, count uint64) {
	if result.reasons == nil {
		result.reasons = make(catalog.SourceOmissionCounts)
	}
	result.reasons[reason] += count
}

// Each native rejection is a separate issue. Keep discovery order for
// equal-priority repairs even when a later name sorts earlier in the CLI.
func (result *catalogOmissions) recordChild(omission catalog.SourceOmission, audit sourceEntryAudit) {
	result.count++
	result.countReason(omission.Reason, 1)
	result.samples.Retain(omission, audit)
	if result.reasons[omission.Reason] <= catalog.MaxIssuesPerReason {
		result.issues = append(result.issues, omission)
	}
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
	return catalog.ScanOmissionReporterFunc(func(collisionCount uint64, collisions []catalog.SourceOmission) {
		once.Do(func() {
			initial.count += collisionCount
			if initial.count == 0 {
				return
			}
			if collisionCount > 0 {
				// Admission bounds its examples independently of the collision count.
				initial.countReason(catalog.SourceOmissionNameCollision, collisionCount)
				issues := collisions[:min(len(collisions), catalog.MaxIssuesPerReason)]
				initial.issues = append(initial.issues, issues...)
				for _, collision := range collisions {
					initial.samples.Retain(collision, sourceEntryAudit{})
				}
			}
			source.publishCatalogOmissions(request, parent, directoryPath, initial)
		})
	})
}

// The desktop combines samples from many directories. Keep the selected root
// and two nearest ancestors without retaining a potentially 64 KiB locator.
func omissionParentHint(root, relative string) string {
	const edgeRunes = 16
	const ellipsis = "\u2026"
	compact := func(name string) string {
		runes := []rune(name)
		if len(runes) <= 2*edgeRunes {
			return name
		}
		return string(runes[:edgeRunes]) + ellipsis + string(runes[len(runes)-edgeRunes:])
	}
	label := compact(root)
	if relative == "" {
		return label
	}
	ancestors, parent, nested := strings.CutLast(relative, "/")
	if nested {
		_, grandparent, deeper := strings.CutLast(ancestors, "/")
		if deeper {
			label += "/" + ellipsis
		}
		label += "/" + compact(grandparent)
	}
	return label + "/" + compact(parent)
}

func (source *SelectedCatalogSource) publishCatalogOmissions(
	request catalog.ScanRequest, parent sourceLocation, path string, result catalogOmissions,
) {
	if source.diagnostics.Enabled() {
		for omission, audit := range result.samples.All {
			source.traceCatalogOmission(request, parent, omission, audit)
		}
		source.traceCatalogOmissionSummary(request, result)
	}
	if source.omissions == nil {
		return
	}
	samples := make([]catalog.SourceOmission, 0, result.samples.Len())
	for omission := range result.samples.All {
		samples = append(samples, omission)
	}
	directory, _ := request.Directory.DirectoryID()
	source.omissions.ObserveSourceOmissions(catalog.SourceOmissions{
		Directory: directory, Generation: request.Generation, Attempt: request.AttemptID,
		DirectoryPath: path, ParentHint: omissionParentHint(source.selected[parent.RootSlot()].Entry().Name(), parent.RelativePath()),
		Count: result.count, ReasonCounts: result.reasons, Samples: samples, Issues: result.issues,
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
	request catalog.ScanRequest, parent sourceLocation, omission catalog.SourceOmission, audit sourceEntryAudit,
) {
	fields := diag.Fields{
		"root_slot":     diag.Uint(uint64(parent.RootSlot())),
		"relative_path": diag.Text(filepath.ToSlash(filepath.Join(parent.RelativePath(), omission.Name))),
		"reason":        diag.Text(string(omission.Reason)),
		"detail":        diag.Text(omission.Detail),
	}
	if omission.Reason == catalog.SourceOmissionNameCollision {
		fields["member_count"] = diag.Uint(omission.EntryCount())
		fields["conflict_kind"] = diag.Text(string(omission.ConflictKind()))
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

func (source *SelectedCatalogSource) traceCatalogOmissionSummary(request catalog.ScanRequest, result catalogOmissions) {
	var sampled uint64
	for sample := range result.samples.All {
		sampled += sample.EntryCount()
	}
	source.diagnostics.Emit(diag.New("catalog_source_omission_summary", diag.Fields{
		"omitted_entries": diag.Uint(result.count), "sampled_entries": diag.Uint(sampled),
		"unsampled_entries": diag.Uint(result.count - sampled),
		"retained_issues":   diag.Uint(uint64(len(result.issues))),
		"reason_counts":     result.reasons.DiagnosticValue(),
	}).Correlate(catalogScanCorrelation(request)))
}
