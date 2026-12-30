package relayconfig

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/windshare/windshare/engine/internal/configjson"
	"github.com/windshare/windshare/engine/internal/statefile"
)

const (
	stateStagingPrefix = ".state-"
	stateLockSuffix    = ".lock"
)

var (
	maxConfigSizeDetail = fmt.Sprintf("exceeds maximum size of %d KiB", maxConfigKiB)

	// ErrCommitPending means the requested settings are durable and readable.
	// ErrCommitUnknown requires checking the current state before another edit.
	ErrCommitPending = statefile.ErrSettingsPending
	ErrCommitUnknown = statefile.ErrSettingsUnknown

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
	FailureCommitPending  FailureKind = "commit_pending"
	FailureCommitUnknown  FailureKind = "commit_unknown"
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
	ReasonRelayEmptyPort          FailureReason = "relay_empty_port"
	ReasonRelayInvalidPort        FailureReason = "relay_invalid_port"
	ReasonRelayURLFormat          FailureReason = "relay_url_format"
	ReasonRelayReservedQuery      FailureReason = "relay_reserved_query"
	ReasonDuplicateRelayIdentity  FailureReason = "duplicate_relay_identity"
	ReasonAmbiguousRelayMount     FailureReason = "ambiguous_relay_mount"
	ReasonActiveRelaySelection    FailureReason = "active_relay_selection"
	ReasonTooManyActiveRelays     FailureReason = "too_many_active_relays"
	ReasonFrontendWhitespace      FailureReason = "frontend_whitespace"
	ReasonFrontendEmptyPort       FailureReason = "frontend_empty_port"
	ReasonFrontendURLFormat       FailureReason = "frontend_url_format"
	ReasonFrontendInvalidHost     FailureReason = "frontend_invalid_host"
	ReasonFrontendInvalidPort     FailureReason = "frontend_invalid_port"
	ReasonTooManyBootstrapNodes   FailureReason = "too_many_bootstrap_nodes"
	ReasonInvalidBootstrapNode    FailureReason = "invalid_bootstrap_node"
	ReasonInvalidRelayMetadataURL FailureReason = "invalid_relay_metadata_url"
	ReasonDiskFull                FailureReason = "disk_full"
	ReasonReadOnlyFilesystem      FailureReason = "read_only_filesystem"
	ReasonFileInUse               FailureReason = "file_in_use"
	ReasonInvalidPath             FailureReason = "invalid_path"
	ReasonSymlinkLoop             FailureReason = "symlink_loop"
	ReasonStorageUnavailable      FailureReason = "storage_unavailable"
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
		if _, _, cause, ok := filesystemError(err.Cause); ok {
			return StructuredDetail{Reason: classifyFilesystemReason(cause)}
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
	return describeError(err, OpLoad)
}

func describeError(err error, fallbackOp AccessOp) (ConfigError, bool) {
	if err == nil {
		return ConfigError{}, false
	}
	if errors.Is(err, ErrEmptyConfigFileEnv) {
		return ConfigError{
			Op:     fallbackOp,
			Kind:   FailureEmptyEnvPath,
			Origin: OriginEnvironment,
			Cause:  ErrEmptyConfigFileEnv,
		}, true
	}
	if cfgErr, ok := errors.AsType[*ConfigError](err); ok {
		return normalizeConfigError(*cfgErr), true
	}
	if isOversizedError(err) {
		var failedPath string
		if _, errPath, _, matched := filesystemError(err); matched && errPath != "" {
			failedPath = errPath
		}
		return ConfigError{
			Op:         fallbackOp,
			Kind:       FailureOversized,
			Path:       failedPath,
			FailedPath: failedPath,
			Cause:      err,
		}, true
	}
	if kind, ok := classifyStateError(err); ok {
		var failedPath string
		if _, errPath, _, matched := filesystemError(err); matched && errPath != "" {
			failedPath = errPath
		}
		return ConfigError{
			Op:         fallbackOp,
			Kind:       kind,
			Path:       failedPath,
			FailedPath: failedPath,
			Cause:      err,
		}, true
	}
	if _, errPath, _, ok := filesystemError(err); ok {
		return ConfigError{
			Op:         fallbackOp,
			Kind:       classifyCause(err),
			Path:       errPath,
			FailedPath: errPath,
			Cause:      err,
		}, true
	}
	if hasErrno(err) || errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrPermission) || errors.Is(err, statefile.ErrRecordTooLarge) {
		return ConfigError{
			Op:    fallbackOp,
			Kind:  classifyCause(err),
			Cause: err,
		}, true
	}
	if kind, ok := classifyValidationError(err); ok {
		return ConfigError{Op: fallbackOp, Kind: kind, Cause: err}, true
	}
	return ConfigError{}, false
}

// IsUsageError reports whether err represents a user configuration or
// environment error (empty WINDSHARE_CONFIG_FILE, missing explicit env file on
// load, or invalid/oversized configuration content) rather than an external
// storage or filesystem I/O failure.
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
		return desc.Op == OpLoad && desc.Origin == OriginEnvironment
	default:
		return false
	}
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
	if _, errPath, _, ok := filesystemError(cause); ok && errPath != "" && errPath != rawPath {
		failedPath = resolvePath(errPath)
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
	if errors.Is(err, ErrCommitPending) || errors.Is(err, ErrCommitUnknown) {
		return wrapConfigError(path, origin, op, err)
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
		return wrapConfigError(path, origin, op, err)
	}
	if isStorageFailure(err) {
		// Callbacks only perform storage reads (tx.Read / tx.Operations);
		// tx.Put and tx.Delete buffer in memory until tx.commit runs outside the callback.
		return wrapConfigError(path, origin, OpLoad, err)
	}
	if isOversizedError(err) {
		return wrapConfigError(path, origin, OpSave, err)
	}
	return err
}

// filesystemError extracts the first typed filesystem error in depth-first
// unwrap order so a primary *os.LinkError (such as rename) takes precedence
// over a secondary *fs.PathError joined during deferred cleanup (such as remove).
func filesystemError(err error) (op, path string, cause error, ok bool) {
	if err == nil {
		return "", "", nil, false
	}
	switch typed := err.(type) { //nolint:errorlint // walks unwrap tree depth-first so a primary LinkError outranks a joined cleanup PathError
	case *fs.PathError:
		if typed != nil {
			return typed.Op, typed.Path, typed.Err, true
		}
		return "", "", nil, false
	case *os.LinkError:
		if typed != nil {
			target := typed.New
			if target == "" {
				target = typed.Old
			}
			return typed.Op, target, typed.Err, true
		}
		return "", "", nil, false
	}
	if multi, matched := err.(interface{ Unwrap() []error }); matched {
		for _, child := range multi.Unwrap() {
			if op, path, cause, found := filesystemError(child); found {
				return op, path, cause, true
			}
		}
		return "", "", nil, false
	}
	if inner := errors.Unwrap(err); inner != nil {
		return filesystemError(inner)
	}
	return "", "", nil, false
}

func hasErrno(err error) bool {
	var errno syscall.Errno
	return errors.As(err, &errno) && errno != 0
}

func isStorageFailure(err error) bool {
	if _, ok := classifyStateError(err); ok {
		return true
	}
	if errors.Is(err, statefile.ErrRecordTooLarge) {
		return true
	}
	if _, _, _, ok := filesystemError(err); ok {
		return true
	}
	return hasErrno(err)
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
		if _, errPath, _, ok := filesystemError(desc.Cause); ok && errPath != "" {
			desc.FailedPath = errPath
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
	if isOversizedError(err) {
		return FailureOversized
	}
	if kind, ok := classifyStateError(err); ok {
		return kind
	}
	if errors.Is(err, fs.ErrNotExist) {
		return FailureNotFound
	}
	if errors.Is(err, fs.ErrPermission) {
		return FailurePermission
	}
	if _, _, _, ok := filesystemError(err); ok {
		return FailureStorageIO
	}
	if hasErrno(err) || errors.Is(err, statefile.ErrRecordTooLarge) {
		return FailureStorageIO
	}
	if kind, ok := classifyValidationError(err); ok {
		return kind
	}
	return FailureStorageIO
}

func classifyStateError(err error) (FailureKind, bool) {
	switch {
	case errors.Is(err, ErrCommitPending):
		return FailureCommitPending, true
	case errors.Is(err, ErrCommitUnknown):
		return FailureCommitUnknown, true
	case errors.Is(err, statefile.ErrParentNotDirectory):
		return FailureNotDirectory, true
	case errors.Is(err, statefile.ErrNotRegularFile):
		return FailureNotRegularFile, true
	case errors.Is(err, statefile.ErrCorruptCommit):
		return FailureCorruptCommit, true
	default:
		return "", false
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
