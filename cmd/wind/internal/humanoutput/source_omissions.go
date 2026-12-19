package humanoutput

import (
	"strconv"

	"github.com/windshare/windshare/cmd/wind/internal/terminalcanvas"
	"github.com/windshare/windshare/core/catalog"
)

const skippedDirectoryNote = "  If a directory is skipped, it counts as one item. Its contents are excluded."

func FormatSkippedChildren(directory string, count uint64) string {
	return "The sender skipped " + exactCountedNoun(count, "item", "items") + " in " + strconv.Quote(directory) + "."
}

func formatSourceOmissions(summary catalog.SourceOmissions, symbols Symbols) []terminalcanvas.Line {
	lines := []terminalcanvas.Line{
		statusLine(symbols.Warning, "Sharing skipped "+exactCountedNoun(summary.Count, "source item", "source items")+" in "+escapedDisplay(summary.DirectoryPath), terminalcanvas.StyleWarning),
	}
	for _, sample := range summary.Samples {
		displayName := escapedDisplay(sample.Name)
		if sample.Reason == catalog.SourceOmissionName {
			displayName = escapedCatalogName(sample.Name)
		}
		lines = append(lines, terminalcanvas.Plain("  "+displayName+": "+sourceOmissionReason(sample)))
	}
	unsampled := summary.UnrepresentedCount()
	if unsampled > 0 {
		lines = append(lines, terminalcanvas.Plain("  "+exactCountedNoun(unsampled, "more skipped item", "more skipped items")+"; examples above are limited."))
	}
	if needsSkippedDirectoryNote(summary) {
		lines = append(lines,
			terminalcanvas.Plain(skippedDirectoryNote),
			terminalcanvas.Plain("  After making changes, share again to get a new link."),
		)
	}
	return lines
}

// Link and special-file messages explain their own scope. A reparse point can
// be a directory junction, and unlisted items may hide entire subtrees.
func needsSkippedDirectoryNote(summary catalog.SourceOmissions) bool {
	if summary.UnrepresentedCount() > 0 {
		return true
	}
	for _, sample := range summary.Samples {
		if sample.Reason != catalog.SourceOmissionSymbolicLink && sample.Reason != catalog.SourceOmissionSpecialFile {
			return true
		}
	}
	return false
}

func sourceOmissionReason(sample catalog.SourceOmission) string {
	switch sample.Reason {
	case catalog.SourceOmissionSymbolicLink:
		return "symbolic link not followed. Share its target directly."
	case catalog.SourceOmissionReparsePoint:
		return "reparse point; select the actual file or directory"
	case catalog.SourceOmissionCloudPlaceholder:
		return "item not fully available on this device"
	case catalog.SourceOmissionSpecialFile:
		return "special file; only regular files and directories can be shared"
	case catalog.SourceOmissionName:
		return escapedDisplay(sample.Detail) + "; rename this item"
	case catalog.SourceOmissionNameCollision:
		detail := escapedDisplay(sample.Detail)
		if count := sample.EntryCount(); count > 2 {
			return detail + " (" + exactCountedNoun(count, "item", "items") + " in this group). Give each item a distinct name even when ignoring case and Unicode form."
		}
		return detail + " ignoring letter case or Unicode form. Rename one of them."
	case catalog.SourceOmissionPathTooDeep:
		return "path exceeds " + strconv.Itoa(catalog.MaxPathDepth) + " levels including the shared folder. Share this item or its parent directly."
	case catalog.SourceOmissionPathTooLong:
		return "path exceeds " + strconv.Itoa(catalog.MaxPathBytes) + " UTF-8 bytes. Share this item or its parent directly."
	case catalog.SourceOmissionNativePathTooLong:
		return "local path is too long. Share this item or its parent directly."
	case catalog.SourceOmissionAccessDenied:
		return "access denied. Grant the sender read access and directory traversal access."
	default:
		return "source item not included"
	}
}
