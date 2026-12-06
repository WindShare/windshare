package resumecommand

import (
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/windshare/windshare/cmd/wind/internal/command"
)

// Resume synopses are the single source of truth shared between resumecommand
// help and top-level wind usage.
const (
	RetrySynopsis   = command.Name + " resume retry [-o <directory>] [--operation <id>] [--only <path>]... <link>"
	ListSynopsis    = command.Name + " resume list -o <directory>"
	DiscardSynopsis = command.Name + " resume discard -o <directory> --item <N>"
)

type textRenderer struct{}

func (textRenderer) Usage() string {
	return "Usage:\n" +
		"  " + RetrySynopsis + "\n" +
		"      Continue the matching retained download; never create a new one.\n\n" +
		"  " + ListSynopsis + "\n" +
		"      List unfinished operations owned by that output directory.\n\n" +
		"  " + DiscardSynopsis + "\n" +
		"      Re-list one operation and require the exact confirmation \"discard N\".\n" +
		"      Removes the operation's .windshare-tmp/<op>/ scratch directory; published and unrelated destination files stay.\n\n" +
		"States:\n" +
		"  incomplete                 Unfinished, with no currently usable owned partial.\n" +
		"  resumable                  At least one verified owned partial can continue.\n" +
		"  share-stopped              The share ended; unfinished output can only be discarded.\n" +
		"  source-changed             Remaining shared items changed; a new link is required.\n" +
		"  cleanup-pending            Transfer ended, but scratch directory cleanup remains.\n" +
		"  operation-needs-attention  Root, registry, lease, or operation ownership is uncertain.\n" +
		"  item-blocked               A child cannot be resolved safely; its objects stay.\n" +
		"  running=true               Another process holds the operation; details are not inspected.\n" +
		"  registry_unknown=true      Registry ownership is incomplete, so discard is disabled.\n"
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
	output.WriteByte('\n')
	for _, item := range operation.BlockedItems {
		if item.PathKnown {
			fmt.Fprintf(
				&output,
				"  item-blocked path=%q reason=%q\n",
				item.ArtifactPath,
				item.Reason.String(),
			)
			continue
		}
		fmt.Fprintf(
			&output,
			"  item-blocked path_known=false reason=%q\n",
			item.Reason.String(),
		)
	}
	return output.String(), nil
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
	return fmt.Sprintf(
		"Selected resume operation:\n%sRemoves this operation's .windshare-tmp/<op>/ scratch directory. Published and unrelated destination files are preserved.\nType %q exactly to continue: ",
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
	for _, item := range report.BlockedItems {
		if item.PathKnown {
			fmt.Fprintf(
				&output,
				"  item-blocked path=%q reason=%q\n",
				item.ArtifactPath,
				item.Reason.String(),
			)
			continue
		}
		fmt.Fprintf(
			&output,
			"  item-blocked path_known=false reason=%q\n",
			item.Reason.String(),
		)
	}
	return output.String(), nil
}
