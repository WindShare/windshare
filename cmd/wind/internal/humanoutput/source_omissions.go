package humanoutput

import (
	"strconv"

	"github.com/windshare/windshare/cmd/wind/internal/terminalcanvas"
	"github.com/windshare/windshare/core/catalog"
)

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
	if summary.Count > uint64(len(summary.Samples)) {
		unsampled := summary.Count - uint64(len(summary.Samples))
		lines = append(lines, terminalcanvas.Plain("  "+exactCountedNoun(unsampled, "more skipped item", "more skipped items")+"; examples above are limited."))
	}
	lines = append(lines, terminalcanvas.Plain("  A skipped directory counts as one item; none of its contents are shared. Fix the source and share again to include it."))
	return lines
}

func sourceOmissionReason(sample catalog.SourceOmission) string {
	switch sample.Reason {
	case catalog.SourceOmissionSymbolicLink:
		return "symbolic link; select the actual file or directory"
	case catalog.SourceOmissionReparsePoint:
		return "reparse point; select the actual file or directory"
	case catalog.SourceOmissionCloudPlaceholder:
		return "item not fully available on this device"
	case catalog.SourceOmissionSpecialFile:
		return "special file; only regular files and directories can be shared"
	case catalog.SourceOmissionName:
		return escapedDisplay(sample.Detail) + "; rename this item"
	case catalog.SourceOmissionNameCollision:
		return escapedDisplay(sample.Detail) + " ignoring letter case or Unicode form; rename one of them"
	case catalog.SourceOmissionPathTooDeep:
		return "path exceeds " + strconv.Itoa(catalog.MaxPathDepth) + " levels including the shared folder. Share this item or its parent directly."
	case catalog.SourceOmissionPathTooLong:
		return "path exceeds " + strconv.Itoa(catalog.MaxPathBytes) + " UTF-8 bytes. Share this item or its parent directly."
	case catalog.SourceOmissionAccessDenied:
		return "access denied; grant this sender read access and directory traversal access, then share again"
	default:
		return "source item not included"
	}
}
