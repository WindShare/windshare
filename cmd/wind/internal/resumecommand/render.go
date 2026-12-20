package resumecommand

import (
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/windshare/windshare/cmd/wind/internal/command"
	"github.com/windshare/windshare/cmd/wind/internal/humanoutput"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/engine/recovery"
)

const RetrySynopsis = command.Name + " resume retry [-o <directory>] [--operation <id> [--restart-file <checkpoint-id>]] [--only <path>]..." +
	" [--key <key-string>] [--connectivity auto|relay-only|p2p-only] [--wait-timeout <duration>]" +
	" [-v|--verbose] [--trace <file>|--trace-dir <directory>] <link>"

func ListSynopsis() string {
	return command.Name + " resume list " + rootOption.Syntax()
}

func DiscardSynopsis() string {
	return command.Name + " resume discard " + rootOption.Syntax() + " " + itemOption.Syntax()
}

type textRenderer struct{}

func (textRenderer) Usage() string {
	return "Usage:\n" +
		"  " + RetrySynopsis + "\n" +
		"      Continue the matching retained download; never create a new one.\n\n" +
		"  " + ListSynopsis() + "\n" +
		"      List unfinished operations owned by that output directory.\n\n" +
		"  " + DiscardSynopsis() + "\n" +
		"      Re-list one operation and require the exact confirmation \"discard N\".\n" +
		"      Removes verified files from the .windshare-tmp/<op>/ scratch directory (and an empty unfinished result folder if no files were delivered); published and unrelated destination files stay.\n\n" +
		"States:\n" +
		"  incomplete                 Unfinished, with no currently usable owned partial.\n" +
		"  resumable                  At least one verified owned partial can continue.\n" +
		"  cleanup-pending            Transfer ended, but scratch directory cleanup remains.\n" +
		"  operation-needs-attention  Root, registry, lease, or operation ownership is uncertain.\n" +
		"  item-blocked               A child cannot be resolved safely; its objects stay.\n" +
		"  running=true               Another process holds the operation; details are not inspected.\n" +
		"  registry_unknown=true      Registry ownership is incomplete, so discard is disabled.\n"
}

func CleanupReviewMessage(id receivecontract.OperationID) string {
	return fmt.Sprintf("WindShare could not verify some temporary files. Inspect .windshare-tmp/%x/ in the output directory and move any unverified files, including .part files, elsewhere before retrying cleanup.", id.Bytes())
}

func (textRenderer) Inventory(snapshot resumeInventorySnapshot) (string, bool, error) {
	if !snapshot.Valid() {
		return "", false, errResumeStateContract
	}
	status := resumeListStatusReady
	if snapshot.NeedsAttention() {
		status = resumeListStatusNeedsAttention
	}
	var output strings.Builder
	fmt.Fprintf(
		&output,
		"resume_list_status=%q operations=%d registry_unknown=%t\n",
		status,
		len(snapshot.Operations),
		snapshot.RegistryUnknown,
	)
	for index, operation := range snapshot.Operations {
		rendered, err := renderResumeOperation(index+1, operation)
		if err != nil {
			return "", false, err
		}
		output.WriteString(rendered)
	}
	return output.String(), snapshot.NeedsAttention(), nil
}

func (textRenderer) ListControlStatus(
	status string,
	reason string,
	detail resumeFailureDetail,
) (string, error) {
	if !detail.Valid() {
		return "", errResumeStateContract
	}
	var output strings.Builder
	fmt.Fprintf(&output, "resume_list_status=%q reason=%q", status, reason)
	renderResumeFailureDetail(&output, detail)
	output.WriteByte('\n')
	return output.String(), nil
}

func renderResumeFailureDetail(output *strings.Builder, detail resumeFailureDetail) {
	if output == nil {
		return
	}
	if detail.Stage != 0 {
		fmt.Fprintf(output, " stage=%q", detail.Stage.String())
	}
	if detail.DestinationBinding != 0 {
		fmt.Fprintf(output, " destination_binding_reason=%q", detail.DestinationBinding.String())
	}
	if detail.NativeClass != 0 {
		fmt.Fprintf(output, " native_error_class=%q", detail.NativeClass.String())
	}
}

func renderResumeOperation(itemNumber int, operation resumeOperation) (string, error) {
	if itemNumber <= 0 || !operation.Valid() {
		return "", errResumeStateContract
	}
	var output strings.Builder
	fmt.Fprintf(
		&output,
		"resume_operation=%d state=%q operation_id=%q running=%t item-blocked=%d",
		itemNumber,
		operation.State.String(),
		hex.EncodeToString(operation.ID.Bytes()),
		operation.Running,
		len(operation.BlockedItems),
	)
	if operation.Attention != "" {
		fmt.Fprintf(&output, " reason=%q", operation.Attention)
	}
	if operation.Attention == recovery.AttentionUnclaimed {
		fmt.Fprintf(&output, " review_directory=\".windshare-tmp/%x/\"", operation.ID.Bytes())
	}
	output.WriteByte('\n')
	renderBlockedItems(&output, operation.BlockedItems)
	return output.String(), nil
}

func renderBlockedItems(output *strings.Builder, items []resumeBlockedItem) {
	for _, item := range items {
		if !item.PathKnown {
			fmt.Fprintf(output, "  item-blocked path_known=false reason=%q\n", item.Reason.String())
			continue
		}
		fmt.Fprintf(output, "  item-blocked path=%q reason=%q", item.ArtifactPath, item.Reason.String())
		target := item.ReviewTarget
		switch target.Kind {
		case receivecontract.ReviewTemporaryFile:
			fmt.Fprintf(output, " temporary_file=%q", target.Path)
		case receivecontract.ReviewDestinationFile:
			fmt.Fprintf(output, " destination_file=%q", target.Path)
		case receivecontract.ReviewDirectory:
			fmt.Fprintf(output, " review_directory=%q", target.Path)
		}
		switch extra := item.ConcurrentDestination; extra.Kind {
		case receivecontract.ReviewDestinationFile:
			fmt.Fprintf(output, " destination_file=%q", extra.Path)
		case receivecontract.ReviewDirectory:
			fmt.Fprintf(output, " destination_directory=%q", extra.Path)
		}
		if item.RestartID != "" {
			fmt.Fprintf(output, " restart_id=%q", item.RestartID)
		}
		output.WriteByte('\n')
	}
}

func (textRenderer) DiscardPrompt(
	itemNumber int,
	operation resumeOperation,
	expected string,
) (string, error) {
	preview, err := renderResumeOperation(itemNumber, operation)
	if err != nil {
		return "", err
	}
	// Inventory reads the journal without admitting any files for resume.
	if meta := operation.Retained; meta != nil && operation.State != recovery.OperationCleanupPending {
		if meta.StagedBytes != 0 {
			preview += humanoutput.FormatPendingPartials(meta.StagedBytes, true) + "\n"
		}
		if meta.UnverifiedBytes != 0 {
			preview += "Blocked checkpoints at risk: " + humanoutput.FormatBytesCompactFloor(meta.UnverifiedBytes) + ".\n"
		}
	}
	return fmt.Sprintf(
		"Selected resume operation:\n%sRemoves verified files from the .windshare-tmp/<op>/ scratch directory (and an empty unfinished result folder if no files were delivered). Published and unrelated destination files are preserved.\nType %q exactly to continue: ",
		preview,
		expected,
	), nil
}

func (textRenderer) DiscardControlStatus(
	status string,
	itemNumber int,
	reason string,
	detail resumeFailureDetail,
) (string, error) {
	if !detail.Valid() {
		return "", errResumeStateContract
	}
	var output strings.Builder
	fmt.Fprintf(
		&output,
		"resume_discard_status=%q item=%d reason=%q published_files=%q foreign_objects=%q",
		status,
		itemNumber,
		reason,
		resumePublishedFileTreatment,
		resumeForeignObjectTreatment,
	)
	renderResumeFailureDetail(&output, detail)
	output.WriteByte('\n')
	return output.String(), nil
}

func (textRenderer) DiscardReport(itemNumber int, report resumeDiscardReport) (string, error) {
	if itemNumber <= 0 || !report.Valid() {
		return "", errResumeStateContract
	}
	var output strings.Builder
	fmt.Fprintf(
		&output,
		"resume_discard_status=%q item=%d operation_id=%q published_files=%q foreign_objects=%q",
		report.Status,
		itemNumber,
		hex.EncodeToString(report.ID.Bytes()),
		resumePublishedFileTreatment,
		resumeForeignObjectTreatment,
	)
	if report.Attention != "" {
		fmt.Fprintf(&output, " reason=%q", report.Attention)
	}
	output.WriteByte('\n')
	renderBlockedItems(&output, report.BlockedItems)
	return output.String(), nil
}
