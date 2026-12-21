package relayconfig

import (
	"errors"
	"io/fs"
	"strconv"
	"strings"
	"syscall"
	"unicode"
	"unicode/utf8"

	"github.com/windshare/windshare/engine/internal/statefile"
)

const maxFilesystemOpBytes = 32

// ValidationDiagnostic returns a safe, package-authored validation message when
// err carries specific diagnostic detail beyond bare ErrConfig.
func ValidationDiagnostic(err error) (string, bool) {
	if diag, ok := errors.AsType[configDiagnosticError](err); ok {
		return diag.Error(), true
	}
	if front, ok := errors.AsType[frontURLError](err); ok {
		return front.Error(), true
	}
	if relay, ok := errors.AsType[relayAddressError](err); ok {
		return relay.Error(), true
	}
	return "", false
}

// SafeValidationMessage returns a package-authored validation message for err,
// falling back to the matching static sentinel so untrusted outer wrappers
// never leak arbitrary text.
func SafeValidationMessage(err error) string {
	if diagnostic, ok := ValidationDiagnostic(err); ok {
		return diagnostic
	}
	switch {
	case errors.Is(err, ErrFrontURL):
		return ErrFrontURL.Error()
	case errors.Is(err, ErrRelayURL):
		return ErrRelayURL.Error()
	case errors.Is(err, ErrRepeatedMember):
		return ErrRepeatedMember.Error()
	default:
		return ErrConfig.Error()
	}
}

// FormatLoadError returns a safe, actionable diagnostic for any error returned
// while loading sharing configuration. It is pure and never inspects ambient
// process environment variables or filesystem state.
func FormatLoadError(err error) string {
	return formatBoundaryError(err, OpLoad)
}

// FormatSaveError returns a safe, actionable diagnostic for any error returned
// while saving sharing configuration. If err already carries a typed
// *ConfigError (for example, an OpLoad failure during read-modify-write), its
// recorded operation is preserved rather than overwritten.
func FormatSaveError(err error) string {
	return formatBoundaryError(err, OpSave)
}

func formatBoundaryError(err error, fallbackOp AccessOp) string {
	if err == nil {
		return ""
	}
	if desc, ok := describeError(err, fallbackOp); ok {
		return formatAccessError(desc)
	}
	if fallbackOp == OpSave {
		return genericSaveFailureMessage()
	}
	return genericLoadFailureMessage()
}

func formatAccessError(desc ConfigError) string {
	switch desc.Kind {
	case FailureCommitPending:
		return "Sharing configuration saved. WindShare will finish updating local records automatically."
	case FailureCommitUnknown:
		return "Could not confirm the save. Check the sharing configuration before retrying."
	case FailureEmptyEnvPath:
		return ErrEmptyConfigFileEnv.Error()
	case FailureOversized, FailureRepeatedMember, FailureInvalidRelay, FailureInvalidFront, FailureInvalidContent:
		return formatValidationError(desc)
	default:
		return formatStorageError(desc)
	}
}

func formatValidationError(desc ConfigError) string {
	diagnostic := SafeValidationMessage(desc.Cause)
	if desc.Op == OpSave {
		return diagnostic
	}
	displayPath := sanitizeDisplayPath(desc.Path)
	if displayPath == "" {
		if _, detailed := ValidationDiagnostic(desc.Cause); detailed ||
			errors.Is(desc.Cause, ErrFrontURL) ||
			errors.Is(desc.Cause, ErrRelayURL) ||
			errors.Is(desc.Cause, ErrRepeatedMember) {
			return diagnostic
		}
		return ErrConfig.Error() + "; check windshare/config.json or " + ConfigFileEnvironment
	}
	if desc.Origin == OriginEnvironment {
		return diagnostic + "; edit " + displayPath + " (from " + ConfigFileEnvironment + ") and retry"
	}
	return diagnostic + "; edit " + displayPath + " and retry"
}

func formatStorageError(desc ConfigError) string {
	target := sanitizeDisplayPath(desc.TargetPath())
	if reason := staticStateReason(desc.Kind, desc.Op); reason != "" {
		if target != "" {
			return accessPrefix(desc.Op, desc.Origin) + target + ": " + reason
		}
		return accessPrefix(desc.Op, desc.Origin) + reason
	}
	if formatted, ok := formatFilesystemError(desc, target); ok {
		return formatted
	}
	if causeText := safeFilesystemCause(desc.Cause); causeText != "" {
		if target != "" {
			return accessPrefix(desc.Op, desc.Origin) + target + ": " + causeText
		}
		return accessPrefix(desc.Op, desc.Origin) + causeText
	}
	if target != "" {
		return accessPrefix(desc.Op, desc.Origin) + target
	}
	if desc.Op == OpSave {
		return genericSaveFailureMessage()
	}
	return genericLoadFailureMessage()
}

func formatFilesystemError(desc ConfigError, target string) (string, bool) {
	op, errPath, cause, ok := filesystemError(desc.Cause)
	if !ok {
		return "", false
	}
	if target == "" {
		target = sanitizeDisplayPath(errPath)
	}
	if target == "" {
		return "", false
	}
	if !isSafeFilesystemOp(op) {
		op = "open"
	}
	causeText := safeFilesystemCause(cause)
	if causeText == "" {
		causeText = "failed"
	}
	return accessPrefix(desc.Op, desc.Origin) + op + " " + target + ": " + causeText, true
}

func staticStateReason(kind FailureKind, op AccessOp) string {
	switch kind {
	case FailureNotDirectory:
		return "parent path is not a directory"
	case FailureNotRegularFile:
		if op == OpSave {
			return "destination must be a regular file"
		}
		return "path must be a regular file"
	case FailureCorruptCommit:
		return "pending state commit is invalid"
	default:
		return ""
	}
}

func accessPrefix(op AccessOp, origin PathOrigin) string {
	if origin == OriginEnvironment {
		if op == OpSave {
			return "cannot save sharing configuration to " + ConfigFileEnvironment + ": "
		}
		return "cannot load sharing configuration from " + ConfigFileEnvironment + ": "
	}
	return "cannot " + op.String() + " sharing configuration: "
}

func genericLoadFailureMessage() string {
	return "cannot load sharing configuration; check windshare/config.json or " + ConfigFileEnvironment
}

func genericSaveFailureMessage() string {
	return "cannot save sharing configuration; check the user config directory or " + ConfigFileEnvironment
}

func safeFilesystemCause(err error) string {
	if err == nil {
		return ""
	}
	// Prefer the OS errno text directly so wrappers around a filesystem
	// sentinel cannot leak arbitrary text into stderr.
	var errno syscall.Errno
	if errors.As(err, &errno) && errno != 0 {
		return errno.Error()
	}
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return fs.ErrNotExist.Error()
	case errors.Is(err, fs.ErrPermission):
		return fs.ErrPermission.Error()
	case errors.Is(err, fs.ErrExist):
		return fs.ErrExist.Error()
	case errors.Is(err, fs.ErrClosed):
		return fs.ErrClosed.Error()
	case errors.Is(err, fs.ErrInvalid):
		return fs.ErrInvalid.Error()
	case errors.Is(err, statefile.ErrRecordTooLarge):
		return statefile.ErrRecordTooLarge.Error()
	default:
		return ""
	}
}

func isSafeFilesystemOp(op string) bool {
	if op == "" || len(op) > maxFilesystemOpBytes {
		return false
	}
	for i := range len(op) {
		c := op[i]
		isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		isDigit := c >= '0' && c <= '9'
		if !isAlpha && !isDigit && c != '_' && c != '-' {
			return false
		}
	}
	return true
}

// sanitizeDisplayPath keeps ordinary local paths readable (including valid '#'
// and non-ASCII names) while ASCII-quoting paths with control/format/separator
// runes or invalid UTF-8 to prevent terminal or log injection.
func sanitizeDisplayPath(raw string) string {
	if raw == "" {
		return ""
	}
	if !utf8.ValidString(raw) || strings.IndexFunc(raw, isUnsafePathRune) >= 0 {
		return strconv.QuoteToASCII(raw)
	}
	return raw
}

func isUnsafePathRune(r rune) bool {
	return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r)
}
