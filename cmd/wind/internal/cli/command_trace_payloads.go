package cli

import (
	"strconv"

	"github.com/windshare/windshare/cmd/wind/internal/humanoutput"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/downloadmetrics"
	"github.com/windshare/windshare/core/transfer"
)

type sharingSubjectPayload struct {
	SubjectKind   string `json:"subject_kind"`
	SelectedItems string `json:"selected_items"`
	FileBytes     string `json:"file_bytes,omitempty"`
}

func sharingSubjectTracePayload(subject humanoutput.SharingSubject) sharingSubjectPayload {
	switch subject.Kind {
	case humanoutput.SharingFile:
		return sharingSubjectPayload{
			SubjectKind:   "file",
			SelectedItems: "1",
			FileBytes:     strconv.FormatUint(subject.FileBytes, 10),
		}
	case humanoutput.SharingDirectory:
		return sharingSubjectPayload{
			SubjectKind:   "directory",
			SelectedItems: "1",
		}
	default:
		return sharingSubjectPayload{
			SubjectKind:   "multiple",
			SelectedItems: strconv.FormatUint(subject.SelectedItems, 10),
		}
	}
}

type networkSetupTracePayload struct {
	Decision             string `json:"decision"`
	Executable           string `json:"executable,omitempty"`
	ConfiguredExecutable string `json:"configured_executable,omitempty"`
	Error                string `json:"error,omitempty"`
	SuggestSetup         bool   `json:"suggest_setup"`
}

type commandFailedTracePayload struct {
	ExitCode       int                `json:"exit_code"`
	Failure        diagnostics.Value  `json:"failure"`
	CleanupFailure *diagnostics.Value `json:"cleanup_failure,omitempty"`
}

type sharingStoppedTracePayload struct {
	Publication     string             `json:"publication"`
	ExitCode        int                `json:"exit_code"`
	ResultElapsedMS string             `json:"result_elapsed_ms"`
	StoppedCleanly  bool               `json:"stopped_cleanly"`
	Failure         *diagnostics.Value `json:"failure,omitempty"`
	CleanupFailure  *diagnostics.Value `json:"cleanup_failure,omitempty"`
}

type downloadConnectivityTracePayload struct {
	DownloadID            string   `json:"download_id"`
	FirstDirectElapsedMS  *string  `json:"first_direct_elapsed_ms"`
	DirectBytes           string   `json:"direct_bytes"`
	ApplicationRelayBytes string   `json:"application_relay_bytes"`
	TURNBytes             string   `json:"turn_bytes"`
	UnknownBytes          string   `json:"unknown_bytes"`
	DirectFraction        *float64 `json:"direct_fraction"`
	FallbackStallMS       string   `json:"fallback_stall_ms"`
	Incomplete            bool     `json:"incomplete"`
	Final                 bool     `json:"final"`
}

func buildDownloadConnectivityPayload(m downloadmetrics.Snapshot) *downloadConnectivityTracePayload {
	summary := &downloadConnectivityTracePayload{
		DownloadID:            m.DownloadID,
		DirectBytes:           strconv.FormatUint(m.DirectBytes, 10),
		ApplicationRelayBytes: strconv.FormatUint(m.ApplicationRelayBytes, 10),
		TURNBytes:             strconv.FormatUint(m.TURNBytes, 10),
		UnknownBytes:          strconv.FormatUint(m.UnknownBytes, 10),
		DirectFraction:        m.DirectFraction,
		FallbackStallMS:       strconv.FormatInt(max(m.FallbackStall.Milliseconds(), 0), 10),
		Incomplete:            m.Incomplete,
		Final:                 m.Final,
	}
	if m.FirstDirectElapsed != nil {
		value := strconv.FormatInt(max(m.FirstDirectElapsed.Milliseconds(), 0), 10)
		summary.FirstDirectElapsedMS = &value
	}
	return summary
}

type transferSettledTracePayload struct {
	SourceOmittedEntries string                            `json:"source_omitted_entries"`
	DownloadConnectivity *downloadConnectivityTracePayload `json:"download_connectivity,omitempty"`
	ResultStatus         string                            `json:"result_status"`
	ExitCode             int                               `json:"exit_code"`
	Drift                string                            `json:"drift"`
	ResultElapsedMS      string                            `json:"result_elapsed_ms"`
	DestinationAdjusted  bool                              `json:"destination_adjusted"`
	NameAdjustments      string                            `json:"name_adjustments,omitempty"`
	FileOutcomes         map[string]string                 `json:"file_outcomes"`
	DirectoryFailures    string                            `json:"directory_failures"`
	OmittedDiagnostics   string                            `json:"omitted_diagnostics"`
	PublishedBytes       string                            `json:"published_bytes"`
	CountersExact        bool                              `json:"counters_exact"`
	Failure              *diagnostics.Value                `json:"failure,omitempty"`
	CleanupFailure       *diagnostics.Value                `json:"cleanup_failure,omitempty"`
}

func fileOutcomesTracePayload(f transfer.FileOutcomeSummary) map[string]string {
	return map[string]string{
		"downloaded_files":           strconv.FormatUint(f.DownloadedFiles, 10),
		"resumed_files":              strconv.FormatUint(f.ResumedFiles, 10),
		"previously_published_files": strconv.FormatUint(f.PreviouslyPublishedFiles, 10),
		"paused_files":               strconv.FormatUint(f.PausedFiles, 10),
		"collision_files":            strconv.FormatUint(f.CollisionFiles, 10),
		"item_blocked_files":         strconv.FormatUint(f.ItemBlockedFiles, 10),
		"failed_files":               strconv.FormatUint(f.FailedFiles, 10),
		"modified_time_warnings":     strconv.FormatUint(f.ModifiedTimeWarnings, 10),
	}
}
