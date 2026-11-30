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

	"github.com/windshare/windshare/engine/internal/configjson"
	"github.com/windshare/windshare/engine/internal/statefile"
)

const (
	maxFilesystemOpBytes = 32
	stateStagingPrefix   = ".state-"
	stateLockSuffix      = ".lock"
)

var (
	maxConfigSizeDetail = fmt.Sprintf("exceeds maximum size of %d KiB", maxConfigKiB)

	// ErrEmptyConfigFileEnv reports that WINDSHARE_CONFIG_FILE is set to an empty
	// string, which cannot name a configuration file.
	ErrEmptyConfigFileEnv = errors.New(
		ConfigFileEnvironment + " is set but empty; set it to a configuration file path or unset it to use the default",
	)
)

// AccessOp identifies whether a configuration storage failure occurred while
// reading or writing saved settings.
type AccessOp uint8

const (
	OpLoad AccessOp = iota
	OpSave
)

func (op AccessOp) String() string {
	if op == OpSave {
		return "save"
	}
	return "load"
}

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

// FailureKind classifies why reading, writing, or validating saved sharing
// configuration failed so CLI and GUI layers can render tailored diagnostics.
type FailureKind string

const (
	FailureEmptyEnvPath   FailureKind = "empty_env_path"
	FailureNotFound       FailureKind = "not_found"
	FailurePermission     FailureKind = "permission_denied"
	FailureNotDirectory   FailureKind = "parent_not_directory"
	FailureNotRegularFile FailureKind = "not_regular_file"
	FailureCorruptCommit  FailureKind = "corrupt_commit"
	FailureStorageIO      FailureKind = "storage_io"
	FailureOversized      FailureKind = "oversized"
	FailureRepeatedMember FailureKind = "repeated_member"
	FailureInvalidRelay   FailureKind = "invalid_relay"
	FailureInvalidFront   FailureKind = "invalid_frontend"
	FailureInvalidContent FailureKind = "invalid_content"
)

// FailureReason provides a machine-readable sub-cause so desktop clients can
// render fully localized diagnostics without embedding raw English Go strings
// or OS-locale errno text.
type FailureReason string

const (
	ReasonRepeatedCaseInsensitive FailureReason = "repeated_case_insensitive"
	ReasonRelayNumericHost        FailureReason = "relay_numeric_host"
	ReasonRelayWhitespace         FailureReason = "relay_whitespace"
	ReasonRelayURLFormat          FailureReason = "relay_url_format"
	ReasonFrontendWhitespace      FailureReason = "frontend_whitespace"
	ReasonFrontendURLFormat       FailureReason = "frontend_url_format"
	ReasonFrontendInvalidHost     FailureReason = "frontend_invalid_host"
	ReasonFrontendInvalidPort     FailureReason = "frontend_invalid_port"
	ReasonTooManyBootstrapNodes   FailureReason = "too_many_bootstrap_nodes"
	ReasonInvalidBootstrapNode    FailureReason = "invalid_bootstrap_node"
	ReasonInvalidRelayMetadataURL FailureReason = "invalid_relay_metadata_url"
	ReasonEnrolledIdentityChanged FailureReason = "enrolled_relay_identity_changed"
	ReasonProfileLimitReached     FailureReason = "profile_limit_reached"
	ReasonDiskFull                FailureReason = "disk_full"
	ReasonReadOnlyFilesystem      FailureReason = "read_only_filesystem"
	ReasonFileInUse               FailureReason = "file_in_use"
	ReasonInvalidPath             FailureReason = "invalid_path"
)

// StructuredDetail carries localized-UI metadata extracted from a ConfigError.
type StructuredDetail struct {
	Field     string
	Member    string
	Reason    FailureReason
	ReasonArg string
}

// configDiagnosticError marks a validation detail authored by relayconfig as
// safe to surface verbatim without echoing untrusted document contents.
type configDiagnosticError struct {
	detail    string
	separator string
	field     string
	reason    FailureReason
	reasonArg string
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

// ConfigError describes a structured failure while reading, writing, or
// validating a saved configuration file. Path and FailedPath store raw resolved
// paths; terminal-safe escaping is applied only when rendering text.
type ConfigError struct {
	Op         AccessOp
	Kind       FailureKind
	Origin     PathOrigin
	Path       string
	FailedPath string
	Cause      error
}

// TargetPath returns the specific failing filesystem target for CLI diagnostics
// when it differs from the settings path, mapping ephemeral staging files back
// to the settings file path.
func (err ConfigError) TargetPath() string {
	if err.FailedPath != "" && !isInternalStagingPath(err.FailedPath) {
		return err.FailedPath
	}
	return err.Path
}

// UserPath returns the user-facing path for GUI diagnostics: it surfaces the
// exact pending commit file for corrupt commits while keeping internal lock and
// staging temp filenames hidden behind the main configuration file path.
func (err ConfigError) UserPath() string {
	if err.Kind == FailureCorruptCommit {
		if err.FailedPath != "" {
			return err.FailedPath
		}
		return err.Path
	}
	if err.FailedPath != "" && !isInternalSidecarPath(err.Path, err.FailedPath) {
		return err.FailedPath
	}
	return err.Path
}

// Detail returns structured location and machine reason metadata for localized
// UI rendering without raw English sentences or OS-locale errno text.
func (err ConfigError) Detail() StructuredDetail {
	switch err.Kind {
	case FailureOversized:
		return StructuredDetail{ReasonArg: strconv.Itoa(maxConfigKiB)}
	case FailureRepeatedMember:
		if rep, ok := configjson.RepeatedMember(err.Cause); ok {
			var reason FailureReason
			if rep.CaseInsensitive {
				reason = ReasonRepeatedCaseInsensitive
			}
			return StructuredDetail{
				Field:  rep.Location,
				Member: rep.Name,
				Reason: reason,
			}
		}
		return StructuredDetail{}
	case FailureInvalidFront:
		if front, ok := errors.AsType[frontURLError](err.Cause); ok {
			return StructuredDetail{Reason: front.reason}
		}
		return StructuredDetail{}
	case FailureInvalidRelay:
		if diag, ok := errors.AsType[configDiagnosticError](err.Cause); ok {
			return StructuredDetail{
				Field:     diag.field,
				Reason:    diag.reason,
				ReasonArg: diag.reasonArg,
			}
		}
		if relay, ok := errors.AsType[relayAddressError](err.Cause); ok {
			reason, arg := relay.structuredReason()
			return StructuredDetail{Reason: reason, ReasonArg: arg}
		}
		return StructuredDetail{}
	case FailureInvalidContent:
		if diag, ok := errors.AsType[configDiagnosticError](err.Cause); ok {
			return StructuredDetail{
				Field:     diag.field,
				Reason:    diag.reason,
				ReasonArg: diag.reasonArg,
			}
		}
		return StructuredDetail{}
	case FailureStorageIO:
		if pathErr, ok := errors.AsType[*fs.PathError](err.Cause); ok {
			return StructuredDetail{Reason: classifyFilesystemReason(pathErr.Err)}
		}
		return StructuredDetail{Reason: classifyFilesystemReason(err.Cause)}
	default:
		return StructuredDetail{}
	}
}

func (err *ConfigError) Unwrap() error {
	if err == nil {
		return nil
	}
	return err.Cause
}

func (err *ConfigError) Error() string {
	if err == nil {
		return ""
	}
	return formatAccessError(normalizeConfigError(*err))
}

// DescribeError extracts a structured configuration access or validation
// failure without inspecting ambient process state. Arbitrary unknown errors
// return ok == false so callers keep untrusted causes opaque.
func DescribeError(err error) (ConfigError, bool) {
	if err == nil {
		return ConfigError{}, false
	}
	if errors.Is(err, ErrEmptyConfigFileEnv) {
		return ConfigError{
			Op:     OpLoad,
			Kind:   FailureEmptyEnvPath,
			Origin: OriginEnvironment,
			Cause:  ErrEmptyConfigFileEnv,
		}, true
	}
	if cfgErr, ok := errors.AsType[*ConfigError](err); ok {
		return normalizeConfigError(*cfgErr), true
	}
	if kind, ok := classifyStateError(err); ok {
		var failedPath string
		if pathErr, ok := errors.AsType[*fs.PathError](err); ok && pathErr.Path != "" {
			failedPath = pathErr.Path
		}
		return ConfigError{
			Op:         OpLoad,
			Kind:       kind,
			Path:       failedPath,
			FailedPath: failedPath,
			Cause:      mapReadError(err),
		}, true
	}
	if pathErr, ok := errors.AsType[*fs.PathError](err); ok {
		return ConfigError{
			Op:         OpLoad,
			Kind:       classifyPathError(pathErr),
			Path:       pathErr.Path,
			FailedPath: pathErr.Path,
			Cause:      pathErr,
		}, true
	}
	if kind, ok := classifyValidationError(err); ok {
		return ConfigError{Op: OpLoad, Kind: kind, Cause: err}, true
	}
	return ConfigError{}, false
}

// IsUsageError reports whether err represents a user configuration or
// environment error (empty WINDSHARE_CONFIG_FILE, missing explicit env file,
// or invalid/oversized configuration content) rather than an external storage
// or filesystem I/O failure.
func IsUsageError(err error) bool {
	desc, ok := DescribeError(err)
	if !ok {
		return false
	}
	switch desc.Kind {
	case FailureEmptyEnvPath, FailureOversized, FailureRepeatedMember,
		FailureInvalidRelay, FailureInvalidFront, FailureInvalidContent:
		return true
	case FailureNotFound:
		return desc.Origin == OriginEnvironment
	default:
		return false
	}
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
	if err == nil {
		return ""
	}
	if desc, ok := DescribeError(err); ok {
		desc.Op = OpLoad
		return formatAccessError(desc)
	}
	return genericLoadFailureMessage()
}

// FormatSaveError returns a safe, actionable diagnostic for any error returned
// while saving sharing configuration.
func FormatSaveError(err error) string {
	if err == nil {
		return ""
	}
	if desc, ok := DescribeError(err); ok {
		desc.Op = OpSave
		return formatAccessError(desc)
	}
	return genericSaveFailureMessage()
}

func wrapConfigError(rawPath string, origin PathOrigin, op AccessOp, cause error) error {
	if cause == nil {
		return nil
	}
	if errors.Is(cause, ErrEmptyConfigFileEnv) {
		return cause
	}
	if _, ok := errors.AsType[*ConfigError](cause); ok {
		return cause
	}
	resolved := resolvePath(rawPath)
	failedPath := resolved
	if pathErr, ok := errors.AsType[*fs.PathError](cause); ok && pathErr.Path != "" && pathErr.Path != rawPath {
		failedPath = resolvePath(pathErr.Path)
	}
	return &ConfigError{
		Op:         op,
		Kind:       classifyCause(cause),
		Origin:     origin,
		Path:       resolved,
		FailedPath: failedPath,
		Cause:      cause,
	}
}

func wrapTransactionError(path string, origin PathOrigin, op AccessOp, err error, inCallback bool) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if errors.Is(err, ErrEmptyConfigFileEnv) || errors.Is(err, ErrCorruptEligibility) {
		return err
	}
	if _, ok := errors.AsType[*ConfigError](err); ok {
		return err
	}
	if !inCallback {
		return wrapConfigError(path, origin, op, mapReadError(err))
	}
	if isStorageFailure(err) {
		return wrapConfigError(path, origin, op, mapReadError(err))
	}
	if isOversizedError(err) {
		return wrapConfigError(path, origin, OpSave, err)
	}
	return err
}

func isStorageFailure(err error) bool {
	if _, ok := classifyStateError(err); ok {
		return true
	}
	_, ok := errors.AsType[*fs.PathError](err)
	return ok
}

func isOversizedError(err error) bool {
	diag, ok := errors.AsType[configDiagnosticError](err)
	return ok && diag.detail == maxConfigSizeDetail
}

func mapReadError(err error) error {
	if errors.Is(err, statefile.ErrRecordTooLarge) {
		return configDiagnosticError{
			detail:    maxConfigSizeDetail,
			reasonArg: strconv.Itoa(maxConfigKiB),
			cause:     err,
		}
	}
	return err
}

func normalizeConfigError(desc ConfigError) ConfigError {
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

func classifyCause(err error) FailureKind {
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
	return FailureStorageIO
}

func classifyStateError(err error) (FailureKind, bool) {
	switch {
	case errors.Is(err, statefile.ErrParentNotDirectory):
		return FailureNotDirectory, true
	case errors.Is(err, statefile.ErrNotRegularFile):
		return FailureNotRegularFile, true
	case errors.Is(err, statefile.ErrCorruptCommit):
		return FailureCorruptCommit, true
	case errors.Is(err, statefile.ErrRecordTooLarge):
		return FailureOversized, true
	default:
		return "", false
	}
}

func classifyPathError(pathErr *fs.PathError) FailureKind {
	switch {
	case errors.Is(pathErr.Err, fs.ErrNotExist):
		return FailureNotFound
	case errors.Is(pathErr.Err, fs.ErrPermission):
		return FailurePermission
	default:
		return FailureStorageIO
	}
}

func classifyValidationError(err error) (FailureKind, bool) {
	switch {
	case errors.Is(err, ErrRepeatedMember):
		return FailureRepeatedMember, true
	case errors.Is(err, ErrRelayURL):
		return FailureInvalidRelay, true
	case errors.Is(err, ErrFrontURL):
		return FailureInvalidFront, true
	case errors.Is(err, ErrConfig):
		if isOversizedError(err) {
			return FailureOversized, true
		}
		return FailureInvalidContent, true
	default:
		return "", false
	}
}

func classifyFilesystemReason(err error) FailureReason {
	if err == nil {
		return ""
	}
	var errno syscall.Errno
	if errors.As(err, &errno) && errno != 0 {
		return classifyErrnoReason(errno)
	}
	if errors.Is(err, fs.ErrInvalid) {
		return ReasonInvalidPath
	}
	return ""
}

func formatAccessError(desc ConfigError) string {
	switch desc.Kind {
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
	if pathErr, ok := errors.AsType[*fs.PathError](desc.Cause); ok {
		if target == "" {
			target = sanitizeDisplayPath(pathErr.Path)
		}
		if target != "" {
			op := pathErr.Op
			if !isSafeFilesystemOp(op) {
				op = "open"
			}
			return accessPrefix(desc.Op, desc.Origin) + op + " " + target + ": " + safeFilesystemCause(pathErr.Err)
		}
	}
	if target != "" {
		return accessPrefix(desc.Op, desc.Origin) + target
	}
	if desc.Op == OpSave {
		return genericSaveFailureMessage()
	}
	return genericLoadFailureMessage()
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

func isInternalStagingPath(path string) bool {
	return strings.HasPrefix(filepath.Base(path), stateStagingPrefix)
}

func isInternalSidecarPath(configPath, failedPath string) bool {
	if isInternalStagingPath(failedPath) {
		return true
	}
	return configPath != "" && failedPath == configPath+stateLockSuffix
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
