package humanoutput

import (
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
	switch {
	case sourceOmissionsMayIncludeDirectory(summary):
		lines = append(lines, terminalcanvas.Plain("  A skipped directory counts as one item; none of its contents are shared. Fix the source and share again to include it."))
	case summary.Count > 1 || len(summary.Samples) > 1:
		lines = append(lines, terminalcanvas.Plain("  Fix the source and share again to include them."))
	default:
		lines = append(lines, terminalcanvas.Plain("  Fix the source and share again to include it."))
	}
	return lines
}

// sourceOmissionsMayIncludeDirectory reports whether the subtree note can apply.
// Links, reparse points, and special files are never traversed as directories,
// so the note is dropped only when every skipped item is listed with one of
// those reasons. Other reasons (names, collisions, access, cloud placeholders)
// and unlisted items can be directories, so they keep the note.
func sourceOmissionsMayIncludeDirectory(summary catalog.SourceOmissions) bool {
	if summary.Count > uint64(len(summary.Samples)) {
		return true
	}
	for _, sample := range summary.Samples {
		switch sample.Reason {
		case catalog.SourceOmissionSymbolicLink, catalog.SourceOmissionReparsePoint, catalog.SourceOmissionSpecialFile:
		default:
			return true
		}
	}
	return false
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
	case catalog.SourceOmissionAccessDenied:
		return "access denied; grant this sender read access and directory traversal access, then share again"
	default:
		return "source item not included"
	}
}
