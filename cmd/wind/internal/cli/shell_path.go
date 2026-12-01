package cli

import (
	"runtime"
	"strings"

	"github.com/windshare/windshare/cmd/wind/internal/terminalcanvas"
)

// outputDirectoryPlaceholder stands in when no -o directory is available or
// when the path cannot be pasted literally into the host shell without
// expansion, quote termination, or terminal escaping altering it.
const outputDirectoryPlaceholder = "<original-directory>"

// windowsUnsafeDoubleQuotedRunes names characters that break or expand inside
// double quotes on Windows shells: PowerShell expands '$' and '`' and parses
// Unicode smart double quotes (U+201C/201D/201E) as quote delimiters; cmd.exe
// expands '%'; and ASCII '"' terminates the quoted argument.
const windowsUnsafeDoubleQuotedRunes = "$`%\"\u201c\u201d\u201e"

// shellArgument is a formatted command-line token safe to splice directly into
// a printed shell command. Keeping it distinct from raw string paths prevents
// unescaped directories from reaching command templates.
type shellArgument string

// formatShellPath renders path as one argument that the target platform's
// shell passes through unchanged. Plain paths stay bare; others use POSIX
// single quotes or Windows double quotes. It returns false when path is empty,
// when terminal display escaping would rewrite any byte or rune (making literal
// copy-paste impossible), or when the target shell syntax cannot quote path
// safely without expansion or quote termination.
func formatShellPath(path string, windows bool) (string, bool) {
	if path == "" || terminalcanvas.EscapeText(path) != path {
		return "", false
	}
	if !strings.HasPrefix(path, "-") && !strings.ContainsFunc(path, func(r rune) bool { return !isPlainShellPathRune(r, windows) }) {
		return path, true
	}
	if windows {
		// Both cmd.exe and Windows PowerShell 5.1 pass a trailing `\"` directly
		// to CommandLineToArgvW, which treats it as an escaped quote and swallows
		// subsequent flags into the -o value.
		if strings.ContainsAny(path, windowsUnsafeDoubleQuotedRunes) || strings.HasSuffix(path, `\`) {
			return "", false
		}
		return `"` + path + `"`, true
	}
	return "'" + strings.ReplaceAll(path, "'", `'\''`) + "'", true
}

func recoveryOutputDirectoryArg(path string, windows bool) shellArgument {
	if formatted, ok := formatShellPath(path, windows); ok {
		return shellArgument(formatted)
	}
	return shellArgument(outputDirectoryPlaceholder)
}

func hostShellIsWindows() bool {
	return runtime.GOOS == "windows"
}

func isPlainShellPathRune(r rune, windows bool) bool {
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
