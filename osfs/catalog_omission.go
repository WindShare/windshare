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
	key      string
}

type catalogOmissions struct {
	count   uint64
	reasons catalog.SourceOmissionCounts
	samples []sampledOmission
}

func (result *catalogOmissions) countReason(reason catalog.SourceOmissionReason, count uint64) {
	if result.reasons == nil {
		result.reasons = make(catalog.SourceOmissionCounts)
	}
	result.reasons[reason] += count
}

func containsReason(samples []sampledOmission, reason catalog.SourceOmissionReason) bool {
	return slices.ContainsFunc(samples, func(sample sampledOmission) bool {
		return sample.omission.Reason == reason
	})
}

func compareSampledOmissions(left, right sampledOmission) int {
	return cmp.Or(
		cmp.Compare(left.key, right.key),
		cmp.Compare(left.omission.Name, right.omission.Name),
		cmp.Compare(left.omission.Reason, right.omission.Reason),
	)
}

// The first item of each reason is protected. Evicting the last repeat
// preserves both the smallest representative and the earliest remaining
// names regardless of when a new reason appears.
func (result *catalogOmissions) retainSample(omission catalog.SourceOmission, audit sourceEntryAudit) {
	item := sampledOmission{omission: omission, audit: audit, key: omission.NameKey()}
	samples := result.samples
	if len(samples) == catalog.MaxSourceOmissionSamples &&
		compareSampledOmissions(item, samples[len(samples)-1]) >= 0 && containsReason(samples, omission.Reason) {
		return
	}

	index, _ := slices.BinarySearchFunc(samples, item, compareSampledOmissions)
	samples = slices.Insert(samples, index, item)
	if len(samples) > catalog.MaxSourceOmissionSamples {
		// There are fewer valid reasons than slots, so a repeat always exists.
		for i := len(samples) - 1; i > 0; i-- {
			if containsReason(samples[:i], samples[i].omission.Reason) {
				samples = slices.Delete(samples, i, i+1)
				break
			}
		}
	}
	result.samples = samples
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
				for _, collision := range collisions {
					initial.retainSample(collision, sourceEntryAudit{})
				}
			}
			source.publishCatalogOmissions(request, parent, directoryPath, initial)
		})
	})
}

func (source *SelectedCatalogSource) publishCatalogOmissions(
	request catalog.ScanRequest, parent sourceLocation, path string, result catalogOmissions,
) {
	if source.diagnostics.Enabled() {
		for _, sample := range result.samples {
			source.traceCatalogOmission(request, parent, sample.omission, sample.audit)
		}
		source.traceCatalogOmissionSummary(request, result)
	}
	if source.omissions == nil {
		return
	}
	samples := make([]catalog.SourceOmission, len(result.samples))
	for i, sample := range result.samples {
		samples[i] = sample.omission
	}
	directory, _ := request.Directory.DirectoryID()
	source.omissions.ObserveSourceOmissions(catalog.SourceOmissions{
		Directory: directory, Generation: request.Generation, Attempt: request.AttemptID,
		DirectoryPath: path, Count: result.count, ReasonCounts: result.reasons, Samples: samples,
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
	sampled := uint64(len(result.samples))
	source.diagnostics.Emit(diag.New("catalog_source_omission_summary", diag.Fields{
		"omitted_entries": diag.Uint(result.count), "sampled_entries": diag.Uint(sampled),
		"unsampled_entries": diag.Uint(result.count - sampled),
		"reason_counts":     result.reasons.DiagnosticValue(),
	}).Correlate(catalogScanCorrelation(request)))
}
