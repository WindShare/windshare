package relayconfig

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"unicode"
	"unicode/utf8"

	"github.com/windshare/windshare/engine/internal/statefile"
)

var (
	maxConfigSizeDetail = fmt.Sprintf("exceeds maximum size of %d KiB", maxConfigKiB)

	// ErrEmptyConfigFileEnv reports that WINDSHARE_CONFIG_FILE is set to an empty
	// string, which cannot name a configuration file.
	ErrEmptyConfigFileEnv = errors.New(
		ConfigFileEnvironment + " is set but empty; set it to a configuration file path or unset it to use the default",
	)
)

// PathOrigin identifies how a configuration file path was chosen.
type PathOrigin uint8

const (
	OriginDefault PathOrigin = iota
	OriginEnvironment
	OriginExplicit
)

func (origin PathOrigin) String() string {
	switch origin {
	case OriginEnvironment:
		return "environment"
	case OriginExplicit:
		return "explicit"
	default:
		return "default"
	}
}

// LoadFailureKind classifies why accessing or validating saved sharing
// configuration failed so CLI and GUI layers can render tailored diagnostics.
type LoadFailureKind string

const (
	FailureEmptyEnvPath          LoadFailureKind = "empty_env_path"
	FailureNotFound              LoadFailureKind = "not_found"
	FailurePermission            LoadFailureKind = "permission_denied"
	FailureNotDirectory          LoadFailureKind = "parent_not_directory"
	FailureDestinationNotRegular LoadFailureKind = "destination_not_regular"
	FailureCorruptCommit         LoadFailureKind = "corrupt_commit"
	FailureUnreadable            LoadFailureKind = "unreadable"
	FailureOversized             LoadFailureKind = "oversized"
	FailureRepeatedMember        LoadFailureKind = "repeated_member"
	FailureInvalidRelay          LoadFailureKind = "invalid_relay"
	FailureInvalidFront          LoadFailureKind = "invalid_frontend"
	FailureInvalidContent        LoadFailureKind = "invalid_content"
)

// configDiagnosticError marks a validation detail authored by relayconfig as
// safe to surface verbatim without echoing untrusted document contents.
type configDiagnosticError struct {
	detail    string
	separator string
	cause     error
}

func (err configDiagnosticError) Error() string {
	sep := ": "
	if err.separator != "" {
		sep = err.separator
	}
	return ErrConfig.Error() + sep + err.detail
}

func (err configDiagnosticError) Is(target error) bool { return target == ErrConfig }
func (err configDiagnosticError) Unwrap() error        { return err.cause }

// LoadError describes a structured failure while accessing or validating a
// saved configuration file. Path and FailedPath store raw resolved paths;
// terminal-safe escaping is applied only when rendering text.
type LoadError struct {
	Kind       LoadFailureKind
	Origin     PathOrigin
	Path       string
	FailedPath string
	Cause      error
}

// TargetPath returns the specific failing filesystem target when it differs
// from the settings file path (for example, a lock file or pending commit log).
func (err LoadError) TargetPath() string {
	if err.FailedPath != "" {
		return err.FailedPath
	}
	return err.Path
}

// SafeDetail returns an optional safe diagnostic detail for structured UI
// rendering when Kind alone does not name the specific field or OS cause.
func (err LoadError) SafeDetail() string {
	switch err.Kind {
	case FailureUnreadable:
		if pathErr, ok := errors.AsType[*fs.PathError](err.Cause); ok {
			if cause := safeFilesystemCause(pathErr.Err); cause != "failed" {
				return cause
			}
		}
		return ""
	case FailureInvalidFront:
		if front, ok := errors.AsType[frontURLError](err.Cause); ok {
			return front.detail
		}
		return ""
	case FailureRepeatedMember, FailureInvalidRelay, FailureInvalidContent:
		if diag, ok := errors.AsType[configDiagnosticError](err.Cause); ok {
			return diag.detail
		}
		if relay, ok := errors.AsType[relayAddressError](err.Cause); ok {
			return relay.Error()
		}
		return ""
	default:
		return ""
	}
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
	return formatAccessError(normalizeLoadError(*err), "load")
}

// DescribeLoadError extracts a structured configuration access or validation
// failure without inspecting ambient process state. Arbitrary unknown errors
// return ok == false so callers keep untrusted causes opaque.
func DescribeLoadError(err error) (LoadError, bool) {
	if err == nil {
		return LoadError{}, false
	}
	if errors.Is(err, ErrEmptyConfigFileEnv) {
		return LoadError{
			Kind:   FailureEmptyEnvPath,
			Origin: OriginEnvironment,
			Cause:  ErrEmptyConfigFileEnv,
		}, true
	}
	if loadErr, ok := errors.AsType[*LoadError](err); ok {
		return normalizeLoadError(*loadErr), true
	}
	if pathErr, ok := errors.AsType[*fs.PathError](err); ok {
		return LoadError{
			Kind:       classifyPathError(pathErr),
			Path:       pathErr.Path,
			FailedPath: pathErr.Path,
			Cause:      pathErr,
		}, true
	}
	if kind, ok := classifyStateError(err); ok {
		return LoadError{Kind: kind, Cause: mapReadError(err)}, true
	}
	if kind, ok := classifyValidationError(err); ok {
		return LoadError{Kind: kind, Cause: err}, true
	}
	return LoadError{}, false
}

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

// FormatLoadError returns a safe, actionable diagnostic for any error returned
// while loading sharing configuration. It is pure and never inspects ambient
// process environment variables or filesystem state.
func FormatLoadError(err error) string {
	if err == nil {
		return ""
	}
	if desc, ok := DescribeLoadError(err); ok {
		return formatAccessError(desc, "load")
	}
	return genericLoadFailureMessage()
}

// FormatSaveError returns a safe, actionable diagnostic for any error returned
// while saving sharing configuration.
func FormatSaveError(err error) string {
	if err == nil {
		return ""
	}
	if desc, ok := DescribeLoadError(err); ok {
		return formatAccessError(desc, "save")
	}
	return genericSaveFailureMessage()
}

func wrapLoadError(rawPath string, origin PathOrigin, cause error) error {
	if cause == nil {
		return nil
	}
	if errors.Is(cause, ErrEmptyConfigFileEnv) {
		return cause
	}
	if _, ok := errors.AsType[*LoadError](cause); ok {
		return cause
	}
	resolved := resolvePath(rawPath)
	failedPath := resolved
	if pathErr, ok := errors.AsType[*fs.PathError](cause); ok && pathErr.Path != "" && pathErr.Path != rawPath {
		failedPath = resolvePath(pathErr.Path)
	}
	return &LoadError{
		Kind:       classifyCause(cause),
		Origin:     origin,
		Path:       resolved,
		FailedPath: failedPath,
		Cause:      cause,
	}
}

func wrapStorageError(path string, origin PathOrigin, err error, fromCallback bool) error {
	if err == nil || fromCallback {
		return err
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return wrapLoadError(path, origin, mapReadError(err))
}

func mapReadError(err error) error {
	if errors.Is(err, statefile.ErrRecordTooLarge) {
		return configDiagnosticError{detail: maxConfigSizeDetail, cause: err}
	}
	return err
}

func normalizeLoadError(desc LoadError) LoadError {
	if errors.Is(desc.Cause, ErrEmptyConfigFileEnv) {
		desc.Kind = FailureEmptyEnvPath
		desc.Origin = OriginEnvironment
		return desc
	}
	if desc.FailedPath == "" {
		if pathErr, ok := errors.AsType[*fs.PathError](desc.Cause); ok && pathErr.Path != "" {
			desc.FailedPath = pathErr.Path
		}
	}
	if desc.Kind == "" {
		desc.Kind = classifyCause(desc.Cause)
	}
	return desc
}

func classifyCause(err error) LoadFailureKind {
	if errors.Is(err, ErrEmptyConfigFileEnv) {
		return FailureEmptyEnvPath
	}
	if kind, ok := classifyStateError(err); ok {
		return kind
	}
	if pathErr, ok := errors.AsType[*fs.PathError](err); ok {
		return classifyPathError(pathErr)
	}
	if kind, ok := classifyValidationError(err); ok {
		return kind
	}
	return FailureUnreadable
}

func classifyStateError(err error) (LoadFailureKind, bool) {
	switch {
	case errors.Is(err, statefile.ErrParentNotDirectory):
		return FailureNotDirectory, true
	case errors.Is(err, statefile.ErrDestinationNotRegular):
		return FailureDestinationNotRegular, true
	case errors.Is(err, statefile.ErrCorruptCommit):
		return FailureCorruptCommit, true
	case errors.Is(err, statefile.ErrRecordTooLarge):
		return FailureOversized, true
	default:
		return "", false
	}
}

func classifyPathError(pathErr *fs.PathError) LoadFailureKind {
	switch {
	case errors.Is(pathErr.Err, fs.ErrNotExist):
		return FailureNotFound
	case errors.Is(pathErr.Err, fs.ErrPermission):
		return FailurePermission
	default:
		return FailureUnreadable
	}
}

func classifyValidationError(err error) (LoadFailureKind, bool) {
	switch {
	case errors.Is(err, ErrRepeatedMember):
		return FailureRepeatedMember, true
	case errors.Is(err, ErrRelayURL):
		return FailureInvalidRelay, true
	case errors.Is(err, ErrFrontURL):
		return FailureInvalidFront, true
	case errors.Is(err, ErrConfig):
		if diag, ok := errors.AsType[configDiagnosticError](err); ok && diag.detail == maxConfigSizeDetail {
			return FailureOversized, true
		}
		return FailureInvalidContent, true
	default:
		return "", false
	}
}

func formatAccessError(desc LoadError, verb string) string {
	switch desc.Kind {
	case FailureEmptyEnvPath:
		return ErrEmptyConfigFileEnv.Error()
	case FailureOversized, FailureRepeatedMember, FailureInvalidRelay, FailureInvalidFront, FailureInvalidContent:
		return formatValidationLoadError(desc)
	default:
		return formatStorageLoadError(desc, verb)
	}
}

func formatValidationLoadError(desc LoadError) string {
	diagnostic := safeValidationMessage(desc.Cause)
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

func formatStorageLoadError(desc LoadError, verb string) string {
	target := sanitizeDisplayPath(desc.TargetPath())
	if pathErr, ok := errors.AsType[*fs.PathError](desc.Cause); ok {
		if target == "" {
			target = sanitizeDisplayPath(pathErr.Path)
		}
		if target != "" {
			op := pathErr.Op
			if !isSafeFilesystemOp(op) {
				op = "open"
			}
			return accessPrefix(verb, desc.Origin) + op + " " + target + ": " + safeFilesystemCause(pathErr.Err)
		}
	}
	if reason := staticStateReason(desc.Kind); reason != "" {
		if target != "" {
			return accessPrefix(verb, desc.Origin) + target + ": " + reason
		}
		return accessPrefix(verb, desc.Origin) + reason
	}
	if target != "" {
		return accessPrefix(verb, desc.Origin) + target
	}
	if verb == "save" {
		return genericSaveFailureMessage()
	}
	return genericLoadFailureMessage()
}

func staticStateReason(kind LoadFailureKind) string {
	switch kind {
	case FailureNotDirectory:
		return "parent path is not a directory"
	case FailureDestinationNotRegular:
		return "destination must be a regular file"
	case FailureCorruptCommit:
		return "pending state commit is invalid"
	default:
		return ""
	}
}

func accessPrefix(verb string, origin PathOrigin) string {
	if origin == OriginEnvironment {
		return "cannot " + verb + " sharing configuration from " + ConfigFileEnvironment + ": "
	}
	return "cannot " + verb + " sharing configuration: "
}

func genericLoadFailureMessage() string {
	return "cannot load sharing configuration; check windshare/config.json or " + ConfigFileEnvironment
}

func genericSaveFailureMessage() string {
	return "cannot save sharing configuration; check the user config directory or " + ConfigFileEnvironment
}

func safeValidationMessage(err error) string {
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

const maxFilesystemOpBytes = 32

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

func resolvePath(raw string) string {
	if raw == "" {
		return ""
	}
	if absolute, err := filepath.Abs(raw); err == nil {
		return absolute
	}
	return raw
}

// sanitizeDisplayPath keeps ordinary local paths readable (including valid '#'
// and non-ASCII names) while ASCII-quoting paths with control/format runes or
// invalid UTF-8 to prevent terminal or log injection.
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
	return unicode.IsControl(r) || unicode.Is(unicode.Cf, r)
}
