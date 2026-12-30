package cli

import (
	"runtime"
	"strings"

	"github.com/windshare/windshare/cmd/wind/internal/terminalcanvas"
)

const (
	// outputDirectoryPlaceholder stands in when no -o directory is available or
	// when the path cannot be pasted literally into the host shell without
	// expansion, quote termination, or terminal escaping altering it.
	outputDirectoryPlaceholder = "<original-directory>"
	// relayURLPlaceholder stands in when a relay URL cannot be pasted literally
	// into the host shell without expansion, quote termination, or terminal
	// escaping altering it.
	relayURLPlaceholder = "<url>"
)

// windowsUnsafeDoubleQuotedRunes names characters that break or expand inside
// double quotes on Windows shells: PowerShell expands '$' and '`' and parses
// Unicode smart double quotes (U+201C/201D/201E) as quote delimiters; cmd.exe
// expands '%'; and ASCII '"' terminates the quoted argument.
const windowsUnsafeDoubleQuotedRunes = "$`%\"\u201c\u201d\u201e"

// shellArgument is a formatted command-line token safe to splice directly into
// a printed shell command. Keeping it distinct from raw strings prevents
// unescaped paths or remote URLs from reaching command templates.
type shellArgument string

// formatShellArgument renders value as one argument that the target platform's
// shell passes through unchanged. Plain tokens stay bare; others use POSIX
// single quotes or Windows double quotes. It returns false when value is empty,
// when terminal display escaping would rewrite any byte or rune (making literal
// copy-paste impossible), or when the target shell syntax cannot quote value
// safely without expansion or quote termination.
func formatShellArgument(value string, windows bool) (shellArgument, bool) {
	if value == "" || terminalcanvas.EscapeText(value) != value {
		return "", false
	}
	if !strings.HasPrefix(value, "-") && !strings.ContainsFunc(value, func(r rune) bool { return !isPlainShellArgumentRune(r, windows) }) {
		return shellArgument(value), true
	}
	if windows {
		// Both cmd.exe and Windows PowerShell 5.1 pass a trailing `\"` directly
		// to CommandLineToArgvW, which treats it as an escaped quote and swallows
		// subsequent flags into the argument value.
		if strings.ContainsAny(value, windowsUnsafeDoubleQuotedRunes) || strings.HasSuffix(value, `\`) {
			return "", false
		}
		return shellArgument(`"` + value + `"`), true
	}
	return shellArgument("'" + strings.ReplaceAll(value, "'", `'\''`) + "'"), true
}

func recoveryOutputDirectoryArg(path string, windows bool) shellArgument {
	if formatted, ok := formatShellArgument(path, windows); ok {
		return formatted
	}
	return shellArgument(outputDirectoryPlaceholder)
}

func relayURLCommandArg(raw string, windows bool) shellArgument {
	// Setup and cleanup can target unsaved addresses with private routing data.
	if strings.Contains(raw, "?") {
		return shellArgument(relayURLPlaceholder)
	}
	if formatted, ok := formatShellArgument(raw, windows); ok {
		return formatted
	}
	return shellArgument(relayURLPlaceholder)
}

func hostShellIsWindows() bool {
	return runtime.GOOS == "windows"
}

func isPlainShellArgumentRune(r rune, windows bool) bool {
	switch {
	case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		return true
	case r == '\\':
		return windows
	}
	// Omit characters that some shell treats specially even mid-word, such as
	// PowerShell's ',' and cmd's '%'.
	return strings.ContainsRune("/._-+:", r)
}
