package relayconfig

import (
	"errors"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"unicode"
	"unicode/utf8"

	"github.com/windshare/windshare/engine/internal/statefile"
)

const maxConfigSizeDetail = "exceeds maximum size of 64 KiB"

// ErrEmptyPath reports that WINDSHARE_CONFIG is explicitly set to an empty
// string, which cannot name a configuration file.
var ErrEmptyPath = errors.New(PathEnvironment + " is set but empty; set it to a configuration file or unset it to use the default")

// configDiagnosticError marks a validation detail authored by relayconfig as
// safe to surface verbatim without echoing untrusted document contents.
type configDiagnosticError struct {
	detail string
	cause  error
}

func (err configDiagnosticError) Error() string {
	return ErrConfig.Error() + ": " + err.detail
}

func (err configDiagnosticError) Is(target error) bool {
	return target == ErrConfig
}

func (err configDiagnosticError) Unwrap() error {
	return err.cause
}

// LoadError describes a failure while reading or validating a saved
// configuration file. It carries the resolved location attempted and whether
// WINDSHARE_CONFIG selected it so callers can format diagnostics purely from
// the error without inspecting ambient environment state.
type LoadError struct {
	Path     string
	Explicit bool
	Cause    error

	// failedPath preserves the specific filesystem target (for example a lock
	// or commit record) when it differs from the configured settings path.
	failedPath string
}

func (err *LoadError) Unwrap() error {
	if err == nil {
		return nil
	}
	return err.Cause
}

func (err *LoadError) Error() string {
	if err == nil {
		return ""
	}
	if errors.Is(err.Cause, ErrEmptyPath) {
		return ErrEmptyPath.Error()
	}
	displayPath := sanitizeDisplayPath(err.Path)
	targetPath := displayPath
	if err.failedPath != "" {
		targetPath = sanitizeDisplayPath(err.failedPath)
	}
	if message, ok := formatPathError(err.Cause, targetPath, err.Explicit); ok {
		return message
	}
	if errors.Is(err.Cause, ErrConfig) || errors.Is(err.Cause, ErrFrontURL) || errors.Is(err.Cause, ErrRelayURL) || errors.Is(err.Cause, ErrRepeatedMember) {
		diagnostic := safeConfigDiagnostic(err.Cause)
		if displayPath == "" {
			return diagnostic
		}
		if err.Explicit {
			return diagnostic + "; edit " + displayPath + " (from " + PathEnvironment + ") and retry"
		}
		return diagnostic + "; edit " + displayPath + " and retry"
	}
	if displayPath != "" {
		if err.Explicit {
			return "cannot load sharing configuration from " + PathEnvironment + ": " + displayPath
		}
		return "cannot load sharing configuration: " + displayPath
	}
	return genericLoadFailureMessage()
}

// FormatLoadError returns a safe, actionable diagnostic for any error returned
// while loading sharing configuration. It is pure and never inspects ambient
// process environment variables or filesystem state.
func FormatLoadError(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, ErrEmptyPath) {
		return ErrEmptyPath.Error()
	}
	if loadErr, ok := errors.AsType[*LoadError](err); ok {
		return loadErr.Error()
	}
	if message, ok := formatPathError(err, "", false); ok {
		return message
	}
	switch {
	case errors.Is(err, ErrFrontURL), errors.Is(err, ErrRelayURL), errors.Is(err, ErrRepeatedMember):
		return err.Error()
	case errors.Is(err, ErrConfig):
		if diagnostic, ok := errors.AsType[configDiagnosticError](err); ok {
			return diagnostic.Error()
		}
		return ErrConfig.Error() + "; check windshare/config.json or " + PathEnvironment
	default:
		return genericLoadFailureMessage()
	}
}

func wrapLoadError(rawPath string, explicit bool, cause error) error {
	if cause == nil {
		return nil
	}
	if errors.Is(cause, ErrEmptyPath) {
		return cause
	}
	resolved := resolveDisplayPath(rawPath)
	failedPath := resolved
	if !hasURLScheme(rawPath) {
		var pathErr *fs.PathError
		if errors.As(cause, &pathErr) && pathErr.Path != "" && pathErr.Path != rawPath {
			failedPath = resolveDisplayPath(pathErr.Path)
		}
	}
	return &LoadError{
		Path:       resolved,
		Explicit:   explicit,
		Cause:      cause,
		failedPath: failedPath,
	}
}

func mapReadError(err error) error {
	if errors.Is(err, statefile.ErrRecordTooLarge) {
		return configDiagnosticError{detail: maxConfigSizeDetail, cause: err}
	}
	return err
}

func genericLoadFailureMessage() string {
	return "cannot load sharing configuration; check windshare/config.json or " + PathEnvironment
}

func safeConfigDiagnostic(err error) string {
	switch {
	case errors.Is(err, ErrFrontURL), errors.Is(err, ErrRelayURL), errors.Is(err, ErrRepeatedMember):
		return err.Error()
	}
	if diagnostic, ok := errors.AsType[configDiagnosticError](err); ok {
		return diagnostic.Error()
	}
	return ErrConfig.Error()
}

func formatPathError(err error, resolvedTarget string, explicit bool) (string, bool) {
	var pathErr *fs.PathError
	if !errors.As(err, &pathErr) {
		return "", false
	}
	target := resolvedTarget
	if target == "" {
		target = sanitizeDisplayPath(pathErr.Path)
	}
	if target == "" {
		return "", false
	}
	op := pathErr.Op
	if op == "" {
		op = "open"
	}
	prefix := "cannot load sharing configuration: "
	if explicit {
		prefix = "cannot load sharing configuration from " + PathEnvironment + ": "
	}
	return prefix + op + " " + target + ": " + safeFilesystemCause(pathErr.Err), true
}

func safeFilesystemCause(err error) string {
	if err == nil {
		return "failed"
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
	default:
		return "failed"
	}
}

func resolveDisplayPath(raw string) string {
	if raw == "" {
		return ""
	}
	if hasURLScheme(raw) {
		return sanitizeDisplayPath(raw)
	}
	if absolute, err := filepath.Abs(raw); err == nil {
		raw = absolute
	}
	return sanitizeDisplayPath(raw)
}

// sanitizeDisplayPath keeps ordinary local paths readable (including valid
// characters like '#'), redacts URL fragments and userinfo only when raw starts
// with a URL scheme, and ASCII-quotes paths containing control characters or
// invalid UTF-8 to prevent terminal or log injection.
func sanitizeDisplayPath(raw string) string {
	if raw == "" {
		return ""
	}
	display := redactURL(raw)
	if !utf8.ValidString(display) || strings.IndexFunc(display, isUnsafePathRune) >= 0 {
		return strconv.QuoteToASCII(display)
	}
	return display
}

func isUnsafePathRune(r rune) bool {
	return unicode.IsControl(r) || unicode.Is(unicode.Cf, r)
}

func hasURLScheme(raw string) bool {
	return urlSchemeEnd(raw) > 0
}

func urlSchemeEnd(raw string) int {
	schemeEnd := strings.Index(raw, "://")
	if schemeEnd <= 0 {
		return -1
	}
	for i := range schemeEnd {
		c := raw[i]
		isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		isDigit := c >= '0' && c <= '9'
		if i == 0 && !isAlpha {
			return -1
		}
		if !isAlpha && !isDigit && c != '+' && c != '-' && c != '.' {
			return -1
		}
	}
	return schemeEnd
}

func redactURL(raw string) string {
	schemeEnd := urlSchemeEnd(raw)
	if schemeEnd <= 0 {
		return raw
	}
	sanitized := raw
	if prefix, _, hasFragment := strings.Cut(sanitized, "#"); hasFragment {
		sanitized = prefix + "#<redacted>"
	}
	rest := sanitized[schemeEnd+3:]
	authorityEnd := strings.IndexAny(rest, "/?#")
	authority := rest
	if authorityEnd >= 0 {
		authority = rest[:authorityEnd]
	}
	if at := strings.LastIndexByte(authority, '@'); at >= 0 {
		sanitized = sanitized[:schemeEnd+3] + "<redacted>@" + rest[at+1:]
	}
	return sanitized
}
