package engine

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/url"
	"strconv"
	"time"

	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/networkendpoint"
	"github.com/windshare/windshare/core/session"
	"github.com/windshare/windshare/core/transfer"
	transferfault "github.com/windshare/windshare/core/transfer/fault"
	"github.com/windshare/windshare/engine/internal/networkruntime"
	"github.com/windshare/windshare/engine/internal/receive"
	"github.com/windshare/windshare/engine/internal/share"
	"github.com/windshare/windshare/engine/internal/task"
	"github.com/windshare/windshare/engine/networkdirectory"
	"github.com/windshare/windshare/engine/output"
	"github.com/windshare/windshare/engine/relayprofile"
	v2 "github.com/windshare/windshare/relay/protocol/v2"
	"github.com/windshare/windshare/transport/relayv2"
	wsrtc "github.com/windshare/windshare/transport/webrtc"
)

// FailureCode is the closed domain error vocabulary exposed by Engine to native
// hosts and CLI presenters without leaking raw provider error strings.
type FailureCode string

const (
	FailureUnexpected                    FailureCode = "unexpected"
	FailureCanceled                      FailureCode = "canceled"
	FailureDeadline                      FailureCode = "deadline"
	FailureInvalidInput                  FailureCode = "invalid_input"
	FailureNetworkUnavailable            FailureCode = "network_unavailable"
	FailureProxyAuth                     FailureCode = FailureCode(networkruntime.ProxyAuth)
	FailureProxyConfig                   FailureCode = FailureCode(networkruntime.ProxyConfig)
	FailureProxyUnavailable              FailureCode = FailureCode(networkruntime.ProxyUnavailable)
	FailureCapabilityInvalid             FailureCode = "capability_invalid"
	FailureSelectionMissing              FailureCode = "selection_missing"
	FailureSelectionCollision            FailureCode = "selection_collision"
	FailurePublication                   FailureCode = "capability_publication"
	FailureAccountStorageError           FailureCode = "account_storage_error"
	FailureAccountRegistrationPaused     FailureCode = "account_registration_paused"
	FailureRelayRejected                 FailureCode = "relay_rejected"
	FailureRelayUnavailable              FailureCode = "relay_unavailable"
	FailureRelayAliasUnresolved          FailureCode = "relay_alias_unresolved"
	FailureRelayNotFound                 FailureCode = "relay_not_found"
	FailureRelayStopped                  FailureCode = "relay_stopped"
	FailureRelayAccessDenied             FailureCode = "relay_access_denied"
	FailureRelayAnonymousDisallowed      FailureCode = "relay_anonymous_disallowed"
	FailureRelayRouteNotFound            FailureCode = "relay_route_not_found"
	FailureShareNotReady                 FailureCode = "share_not_ready"
	FailureShareStopped                  FailureCode = "share_stopped"
	FailureDirectUnavailable             FailureCode = "direct_unavailable"
	FailureDirectPolicy                  FailureCode = "direct_policy"
	FailureDirectBusy                    FailureCode = "direct_busy"
	FailureSourceUnavailable             FailureCode = "source_unavailable"
	FailureSourceChanged                 FailureCode = "source_changed"
	FailureSourceMissing                 FailureCode = "source_missing"
	FailureSourceAccessDenied            FailureCode = "source_access_denied"
	FailureSourceUnsupported             FailureCode = "source_unsupported"
	FailureSourceCloudPlaceholder        FailureCode = "source_cloud_placeholder"
	FailureSourceOmitted                 FailureCode = "source_omitted"
	FailureSourceInvalidName             FailureCode = "source_invalid_name"
	FailureSourceFilesystemRoot          FailureCode = "source_filesystem_root"
	FailureCatalogUnavailable            FailureCode = "catalog_unavailable"
	FailureSessionFailed                 FailureCode = "session_failed"
	FailureOutputFailed                  FailureCode = "output_failed"
	FailureOutputNoSpace                 FailureCode = "output_no_space"
	FailureDestinationBinding            FailureCode = "destination_binding_failed"
	FailureOutputBusy                    FailureCode = "output_busy"
	FailureOutputOperationAlreadyRunning FailureCode = "output_operation_already_running"
	FailureOutputNeedsAttention          FailureCode = "output_needs_attention"
	FailureRetainedOutputMissing         FailureCode = "retained_output_missing"
	FailureDestinationCollision          FailureCode = "destination_collision"
	FailureCheckpointFailed              FailureCode = "checkpoint_failed"
	FailureCheckpointRevisionConflict    FailureCode = "checkpoint_revision_conflict"
	FailureCheckpointInvalid             FailureCode = "checkpoint_invalid"
	FailureOwnedObjectUnknown            FailureCode = "owned_object_unknown"
)

type DestinationBindingReason = output.DestinationBindingReason

const (
	DestinationBindingAccessDenied          = output.DestinationBindingAccessDenied
	DestinationBindingNotFound              = output.DestinationBindingNotFound
	DestinationBindingNotADirectory         = output.DestinationBindingNotADirectory
	DestinationBindingReadOnly              = output.DestinationBindingReadOnly
	DestinationBindingUnsupportedFilesystem = output.DestinationBindingUnsupportedFilesystem
	DestinationBindingNoSpace               = output.DestinationBindingNoSpace
	DestinationBindingInUse                 = output.DestinationBindingInUse
	DestinationBindingIO                    = output.DestinationBindingIO
	DestinationBindingChanged               = output.DestinationBindingChanged
	DestinationBindingInvalidPath           = output.DestinationBindingInvalidPath
)

type InvalidNameReason = catalog.InvalidNameReason

const (
	InvalidNameInvalidUTF8     = catalog.InvalidNameInvalidUTF8
	InvalidNameEmptyOrRelative = catalog.InvalidNameEmptyOrRelative
	InvalidNameTooLong         = catalog.InvalidNameTooLong
	InvalidNamePathSeparator   = catalog.InvalidNamePathSeparator
	InvalidNameControlOrFormat = catalog.InvalidNameControlOrFormat
)

// SourceInvalidName carries privacy-safe catalog name rejection details
// without retaining raw filenames or provider text.
type SourceInvalidName struct {
	Reason       InvalidNameReason
	Character    rune
	HasCharacter bool
}

func (detail SourceInvalidName) IsZero() bool { return detail == SourceInvalidName{} }

func (detail SourceInvalidName) Valid() bool {
	if !detail.Reason.Valid() {
		return false
	}
	if detail.HasCharacter {
		return detail.Reason == InvalidNameControlOrFormat &&
			catalog.IsRejectedControlOrFormat(detail.Character)
	}
	return detail.Character == 0
}

func (detail SourceInvalidName) CodePoint() string {
	if detail.Reason != InvalidNameControlOrFormat || !detail.HasCharacter {
		return ""
	}
	return fmt.Sprintf("%U", detail.Character)
}

type SelectionCollision struct {
	FirstPath  string `json:"first_path"`
	SecondPath string `json:"second_path"`
}

// Failure is the privacy-safe domain failure classification derived from an
// engine error. It never retains raw provider error text or secret material.
type Failure struct {
	Code               FailureCode
	SourcePath         string
	DestinationPath    string
	DestinationBinding DestinationBindingReason
	SourceInvalidName  SourceInvalidName
	RelayBaseHint      networkendpoint.RelayBaseHint
	SelectionCollision *SelectionCollision
	Fault              transferfault.Fault
	RetryAfter         time.Duration
}

func (f Failure) Valid() bool {
	if f.Code == "" {
		return false
	}
	if f.DestinationBinding != 0 &&
		(f.Code != FailureDestinationBinding || !f.DestinationBinding.Valid()) {
		return false
	}
	if !f.SourceInvalidName.IsZero() &&
		(f.Code != FailureSourceInvalidName || !f.SourceInvalidName.Valid()) {
		return false
	}
	return true
}

func (f Failure) DiagnosticValue() diagnostics.Value {
	fields := diagnostics.Fields{
		"code": diagnostics.Text(string(f.Code)),
	}
	if f.Code == FailureDestinationBinding && f.DestinationBinding.Valid() {
		fields["destination_binding_reason"] = diagnostics.Text(f.DestinationBinding.String())
	}
	if f.Code == FailureSourceInvalidName && f.SourceInvalidName.Valid() {
		fields["invalid_name_reason"] = diagnostics.Text(f.SourceInvalidName.Reason.String())
		if codePoint := f.SourceInvalidName.CodePoint(); codePoint != "" {
			fields["invalid_name_code_point"] = diagnostics.Text(codePoint)
		}
	}
	if f.Fault.Valid() {
		fields["fault"] = diagnostics.Object(diagnostics.Fields{
			"domain": diagnostics.Text(f.Fault.Domain().String()),
			"scope":  diagnostics.Text(f.Fault.Scope().String()),
			"code":   diagnostics.Number(float64(f.Fault.Code())),
		})
	}
	if f.RetryAfter > 0 {
		fields["retry_after_ms"] = diagnostics.Text(strconv.FormatInt(f.RetryAfter.Milliseconds(), 10))
	}
	return diagnostics.Object(fields)
}

// DescribeFailure classifies an engine or adapter error into a stable,
// privacy-safe Failure value. Returns (zero, false) only when cause is nil.
func DescribeFailure(cause error) (Failure, bool) {
	if cause == nil {
		return Failure{}, false
	}
	if f, ok := classifyError(cause); ok {
		return f, true
	}
	return Failure{Code: FailureUnexpected}, true
}

func classifyError(cause error) (Failure, bool) {
	if cause == nil {
		return Failure{}, false
	}
	// Process-wide structural shutdown invariant leaks supersede any co-joined
	// *TaskCleanupError so engine close failures never misclassify as
	// destination, source, or relay faults.
	if isStructuralShutdownError(cause) {
		return Failure{Code: FailureUnexpected}, true
	}
	if f, ok := classifyDomainError(cause); ok {
		return f, true
	}
	if f, ok := classifyRecoveryOutcome(cause); ok {
		return f, true
	}
	if f, ok := classifyTransportError(cause); ok {
		return f, true
	}
	if f, ok := classifySentinelError(cause); ok {
		return f, true
	}
	if _, ok := output.FindDiagnostic(cause); ok {
		return Failure{Code: FailureOutputFailed}, true
	}
	return classifyStdlibError(cause)
}

func classifyDomainError(cause error) (Failure, bool) {
	// Typed receive settlement failures own precedence over wrapped causes.
	if reason, ok := errors.AsType[receive.Failure](cause); ok {
		if f, known := classifyReceiveFailure(reason); known {
			return f, true
		}
		if f, known := classifyError(reason.Cause); known {
			if f.Code == FailureDestinationBinding && reason.Destination != "" && f.DestinationPath == "" {
				f.DestinationPath = reason.Destination
			}
			return f, true
		}
		return Failure{Code: FailureUnexpected}, true
	}
	// Preserve source-selection context before generic I/O classification.
	if selected, ok := errors.AsType[*catalog.SelectionError](cause); ok && selected != nil {
		if inner, known := classifySelectionCause(selected.Cause); known {
			if isSourcePathFailureCode(inner.Code) && selected.Label != "" {
				inner.SourcePath = selected.Label
			}
			return inner, true
		}
	}
	if errors.Is(cause, catalog.ErrFilesystemRootSelection) {
		return Failure{Code: FailureSourceFilesystemRoot}, true
	}
	if source, ok := errors.AsType[*catalog.SourceError](cause); ok && source != nil {
		if f, known := classifySourceFailure(source.Failure); known {
			return f, true
		}
	}
	if diagnostic, ok := output.FindDiagnostic(cause); ok {
		if f, known := classifyOutputDiagnostic(cause, diagnostic); known {
			return f, true
		}
	}
	if collision, ok := errors.AsType[*catalog.SelectionNameCollisionError](cause); ok && collision != nil {
		return Failure{
			Code: FailureSelectionCollision,
			SelectionCollision: &SelectionCollision{
				FirstPath:  collision.FirstLabel,
				SecondPath: collision.SecondLabel,
			},
		}, true
	}
	return classifyBoundaryError(cause)
}

func classifyBoundaryError(cause error) (Failure, bool) {
	if boundary, ok := errors.AsType[*transferfault.BoundaryError](cause); ok && boundary != nil {
		f, known := FailureFromFault(boundary.Fault())
		if known && f.RetryAfter == 0 {
			f.RetryAfter = receive.BrowseErrorRetryAfter(cause)
		}
		return f, known
	}
	if errors.Is(cause, catalog.ErrDirectoryStale) {
		return Failure{Code: FailureSourceChanged}, true
	}
	return Failure{}, false
}

// classifyRecoveryOutcome promotes aggregate receiver-recovery decisions that
// supersede the individual per-route transport failures joined underneath them.
// ErrReceiverUnavailable intentionally stays below transport errors so initial
// join outages keep specific relay diagnostics (unavailability, RetryAfter,
// route hints) instead of collapsing every network failure into not-found.
// ErrReceiverDescriptorAuthentication is likewise omitted here: receive settles
// FailureCapabilityInvalid atomically with FailureUsage/RecoveryInvalidRequest
// on unproven initial joins, keeping class, recovery reason, and code aligned.
func classifyRecoveryOutcome(cause error) (Failure, bool) {
	switch {
	case session.PeerStopped(cause), errors.Is(cause, relayset.ErrReceiverShareStopped):
		return Failure{Code: FailureShareStopped}, true
	case errors.Is(cause, relayset.ErrReceiverWaitExpired):
		return Failure{Code: FailureDeadline}, true
	}
	join, ok := errors.AsType[*relayset.ReceiverJoinFailure](cause)
	if !ok || join == nil {
		return Failure{}, false
	}
	retry := join.RetryCause()
	if retry == nil {
		return Failure{}, false
	}
	// A refusal belongs to its route. Only the remaining routes explain
	// why the join timed out, and their original delays may have elapsed.
	f, known := classifyError(retry)
	if !known {
		f = Failure{Code: FailureRelayUnavailable}
	}
	f.RetryAfter = join.RetryAfter()
	return f, true
}

func classifyTransportError(cause error) (Failure, bool) {
	if route, ok := errors.AsType[*relayv2.WebSocketRouteError](cause); ok && route != nil {
		return Failure{Code: FailureRelayRouteNotFound, RelayBaseHint: route.BaseHint}, true
	}
	if f, ok := classifyRelayAndAuthorizationErrors(cause); ok {
		return f, true
	}
	if blocked, ok := errors.AsType[*networkdirectory.UnavailableError](cause); ok && blocked != nil {
		switch blocked.Reason {
		case networkruntime.ProxyAuth, networkruntime.ProxyConfig, networkruntime.ProxyUnavailable:
			return Failure{Code: FailureCode(blocked.Reason)}, true
		}
		return Failure{Code: FailureNetworkUnavailable}, true
	}
	if _, ok := errors.AsType[*relayv2.WebSocketDialError](cause); ok {
		return Failure{Code: FailureRelayUnavailable}, true
	}
	if _, ok := errors.AsType[*relayv2.SocketError](cause); ok {
		return Failure{Code: FailureRelayUnavailable}, true
	}
	return Failure{}, false
}

func classifyStdlibError(cause error) (Failure, bool) {
	if _, ok := errors.AsType[*fs.PathError](cause); ok {
		return Failure{Code: FailureOutputFailed}, true
	}
	return classifyNetworkStdlibError(cause)
}

func classifyNetworkStdlibError(cause error) (Failure, bool) {
	if _, ok := errors.AsType[*url.Error](cause); ok {
		return Failure{Code: FailureRelayUnavailable}, true
	}
	if _, ok := errors.AsType[*net.OpError](cause); ok {
		return Failure{Code: FailureRelayUnavailable}, true
	}
	return Failure{}, false
}

func classifySentinelError(cause error) (Failure, bool) {
	switch {
	case errors.Is(cause, context.Canceled), errors.Is(cause, task.ErrCancelled),
		errors.Is(cause, task.ErrApplicationClosed), errors.Is(cause, task.ErrShareStopped),
		errors.Is(cause, task.ErrShareIdleExpired):
		return Failure{Code: FailureCanceled}, true
	case errors.Is(cause, context.DeadlineExceeded):
		return Failure{Code: FailureDeadline}, true
	case errors.Is(cause, share.ErrInvalidChunkSize), errors.Is(cause, share.ErrConfiguration),
		errors.Is(cause, relayprofile.ErrCandidatesRequired):
		return Failure{Code: FailureInvalidInput}, true
	}
	if f, ok := classifyNetworkSentinelError(cause); ok {
		return f, true
	}
	switch {
	case errors.Is(cause, receive.ErrSessionClosed):
		return Failure{Code: FailureCanceled}, true
	case errors.Is(cause, receive.ErrSessionUnavailable):
		return Failure{Code: FailureSessionFailed}, true
	case errors.Is(cause, output.ErrBusy):
		return Failure{Code: FailureOutputBusy}, true
	default:
		return Failure{}, false
	}
}

func classifyNetworkSentinelError(cause error) (Failure, bool) {
	switch {
	case errors.Is(cause, networkruntime.ErrUnavailable):
		return Failure{Code: FailureNetworkUnavailable}, true
	case errors.Is(cause, networkruntime.ErrAliasUnresolved):
		return Failure{Code: FailureRelayAliasUnresolved}, true
	case errors.Is(cause, relayset.ErrReceiverUnavailable):
		return Failure{Code: FailureRelayNotFound}, true
	case errors.Is(cause, relayset.ErrReceiverShareChanged), errors.Is(cause, relayset.ErrReceiverAuthentication):
		return Failure{Code: FailureSessionFailed}, true
	case errors.Is(cause, relayv2.ErrFrameBounds), errors.Is(cause, relayv2.ErrProtocol),
		errors.Is(cause, relayv2.ErrIngressOverflow), errors.Is(cause, relayv2.ErrEgressOverflow),
		errors.Is(cause, relayv2.ErrClosed), errors.Is(cause, relayv2.ErrSessionRetired):
		return Failure{Code: FailureRelayUnavailable}, true
	case errors.Is(cause, wsrtc.ErrNilDataChannel), errors.Is(cause, wsrtc.ErrInvalidDataChannel),
		errors.Is(cause, wsrtc.ErrInvalidFlowControl), errors.Is(cause, wsrtc.ErrChannelNotOpen),
		errors.Is(cause, wsrtc.ErrChannelClosed), errors.Is(cause, wsrtc.ErrRemoteClosed),
		errors.Is(cause, wsrtc.ErrFrameBounds), errors.Is(cause, wsrtc.ErrPeerProtocol),
		errors.Is(cause, wsrtc.ErrTerminalNotAcknowledged), errors.Is(cause, wsrtc.ErrTransport):
		return Failure{Code: FailureDirectUnavailable}, true
	default:
		return Failure{}, false
	}
}

// classifySelectionCause projects selected-root catalog policy errors only
// inside SelectionError so CanonicalPath failures (ErrInvalidPath wrapping
// ErrInvalidName) on receive/output paths cannot misclassify as source names.
func classifySelectionCause(cause error) (Failure, bool) {
	if errors.Is(cause, catalog.ErrFilesystemRootSelection) {
		return Failure{Code: FailureSourceFilesystemRoot}, true
	}
	if f, ok := classifySelectionInvalidName(cause); ok {
		return f, true
	}
	return classifyError(cause)
}

func classifySelectionInvalidName(cause error) (Failure, bool) {
	if errors.Is(cause, catalog.ErrInvalidPath) {
		return Failure{}, false
	}
	if invalid, ok := errors.AsType[*catalog.InvalidNameError](cause); ok && invalid != nil {
		var detail SourceInvalidName
		if invalid.Reason.Valid() {
			detail.Reason = invalid.Reason
			if invalid.Reason == catalog.InvalidNameControlOrFormat &&
				invalid.HasCharacter &&
				catalog.IsRejectedControlOrFormat(invalid.Character) {
				detail.Character = invalid.Character
				detail.HasCharacter = true
			}
		}
		return Failure{Code: FailureSourceInvalidName, SourceInvalidName: detail}, true
	}
	if errors.Is(cause, catalog.ErrInvalidName) {
		return Failure{Code: FailureSourceInvalidName}, true
	}
	return Failure{}, false
}

func isSourcePathFailureCode(code FailureCode) bool {
	switch code {
	case FailureSourceMissing, FailureSourceAccessDenied, FailureSourceUnsupported,
		FailureSourceCloudPlaceholder, FailureSourceUnavailable, FailureSourceChanged,
		FailureSourceInvalidName, FailureSourceFilesystemRoot:
		return true
	default:
		return false
	}
}

func classifySourceFailure(reason catalog.SourceFailure) (Failure, bool) {
	switch reason {
	case catalog.SourceFailureMissing:
		return Failure{Code: FailureSourceMissing}, true
	case catalog.SourceFailureAccessDenied:
		return Failure{Code: FailureSourceAccessDenied}, true
	case catalog.SourceFailureUnsupported:
		return Failure{Code: FailureSourceUnsupported}, true
	case catalog.SourceFailureCloudPlaceholder:
		return Failure{Code: FailureSourceCloudPlaceholder}, true
	case catalog.SourceFailureStale:
		return Failure{Code: FailureSourceChanged}, true
	case catalog.SourceFailureUnavailable:
		return Failure{Code: FailureSourceUnavailable}, true
	default:
		return Failure{}, false
	}
}

func classifyRelayError(relayErr *relayv2.RelayError) (Failure, bool) {
	var code FailureCode
	switch relayErr.Code {
	case v2.ErrorMalformed, v2.ErrorUnsupportedMode, v2.ErrorShareIDCollision,
		v2.ErrorAlreadyRegistered, v2.ErrorChallengeExpired, v2.ErrorInvalidProof,
		v2.ErrorDescriptorInvalid, v2.ErrorResumeStale:
		code = FailureRelayRejected
	case v2.ErrorNotFound:
		code = FailureRelayNotFound
	case v2.ErrorStarting:
		// The relay is reachable, but the share is activating or its sender is
		// in reconnect grace; keep relay-outage diagnostics separate.
		code = FailureShareNotReady
	case v2.ErrorAdmission, v2.ErrorAccessUnavailable:
		code = FailureRelayUnavailable
	case v2.ErrorStopped:
		code = FailureRelayStopped
	case v2.ErrorAccessDenied:
		code = FailureRelayAccessDenied
	default:
		return Failure{}, false
	}
	f := Failure{Code: code}
	if (relayErr.Code == v2.ErrorStarting || relayErr.Code == v2.ErrorAdmission ||
		relayErr.Code == v2.ErrorAccessUnavailable) && relayErr.RetryAfter > 0 {
		f.RetryAfter = relayErr.RetryAfter
	}
	return f, true
}

const (
	transportFailureRankTransient = iota + 1
	transportFailureRankAnonymousDisallowed
	transportFailureRankRelayTerminal
	transportFailureRankAccessDenied
)

func classifyRelayAndAuthorizationErrors(cause error) (Failure, bool) {
	var best Failure
	var bestRank int
	collectRelayAndAuthorizationFailure(cause, &best, &bestRank)
	return best, bestRank > 0
}

//nolint:errorlint // Walk every joined branch without letting AuthorizationError.Cause bypass the outer authorization classification.
func collectRelayAndAuthorizationFailure(err error, best *Failure, bestRank *int) {
	switch failure := err.(type) {
	case *relayset.AuthorizationError:
		if failure != nil {
			f, rank := rankAuthorizationState(failure.State)
			recordRankedFailure(best, bestRank, f, rank)
		}
		return
	case *relayv2.RelayError:
		if failure != nil {
			f, rank := rankRelayError(failure)
			recordRankedFailure(best, bestRank, f, rank)
		}
		return
	case interface{ Unwrap() []error }:
		for _, cause := range failure.Unwrap() {
			collectRelayAndAuthorizationFailure(cause, best, bestRank)
		}
	case interface{ Unwrap() error }:
		collectRelayAndAuthorizationFailure(failure.Unwrap(), best, bestRank)
	}
}

func recordRankedFailure(best *Failure, bestRank *int, candidate Failure, rank int) {
	if rank > *bestRank || (rank > 0 && rank == *bestRank && candidate.RetryAfter > 0 && best.RetryAfter == 0) {
		*best, *bestRank = candidate, rank
	}
}

func rankRelayError(relayErr *relayv2.RelayError) (Failure, int) {
	f, known := classifyRelayError(relayErr)
	if !known {
		return Failure{}, 0
	}
	switch relayErr.Code {
	case v2.ErrorAccessDenied:
		return f, transportFailureRankAccessDenied
	case v2.ErrorAdmission, v2.ErrorAccessUnavailable:
		return f, transportFailureRankTransient
	default:
		return f, transportFailureRankRelayTerminal
	}
}

func rankAuthorizationState(state relayset.AuthorizationState) (Failure, int) {
	switch state {
	case relayset.AuthorizationDenied, relayset.AuthorizationUserActionRequired:
		return Failure{Code: FailureRelayAccessDenied}, transportFailureRankAccessDenied
	case relayset.AuthorizationAnonymousDisallowed:
		return Failure{Code: FailureRelayAnonymousDisallowed}, transportFailureRankAnonymousDisallowed
	case relayset.AuthorizationPendingSetup, relayset.AuthorizationPendingAttribution,
		relayset.AuthorizationExpired, relayset.AuthorizationTemporaryFailure:
		return Failure{Code: FailureRelayUnavailable}, transportFailureRankTransient
	default:
		return Failure{}, 0
	}
}

func classifyReceiveFailure(value receive.Failure) (Failure, bool) {
	if value.Fault.Valid() {
		if value.ReplacementCause != nil && receive.IsTerminalSessionTransportFault(value.Fault) {
			if f, known := classifyReplacementCause(value.ReplacementCause, value.Fault); known {
				return f, true
			}
		}
		return FailureFromFault(value.Fault)
	}
	switch value.Interruption {
	case transfer.TransferInterruptionCanceled:
		return Failure{Code: FailureCanceled}, true
	case transfer.TransferInterruptionDeadline:
		return Failure{Code: FailureDeadline}, true
	}
	switch value.Local {
	case receive.LocalSourceOmitted:
		return Failure{Code: FailureSourceOmitted}, true
	case receive.LocalSelectionMissing:
		return Failure{Code: FailureSelectionMissing}, true
	case receive.LocalRevisionConflict:
		return Failure{Code: FailureCheckpointRevisionConflict}, true
	case receive.LocalCheckpointInvalid:
		return Failure{Code: FailureCheckpointInvalid}, true
	case receive.LocalOwnedObjectUnknown:
		return Failure{Code: FailureOwnedObjectUnknown}, true
	case receive.LocalDestinationCollision:
		return Failure{Code: FailureDestinationCollision}, true
	}
	if code, ok := classifyReceiveCode(value.Code); ok {
		return Failure{Code: code}, true
	}
	return Failure{}, false
}

// classifyReplacementCause projects the authoritative cause of a failed session
// replacement while preserving the transfer's terminal SessionTransport fault.
// Raw context cancellation/deadline sentinels and local filesystem errors are
// intentionally excluded: caller interruption settles as TransferInterruption,
// whereas child dial timeouts or local wrappers must not disguise a session
// replacement failure as caller cancellation.
func classifyReplacementCause(cause error, transportFault transferfault.Fault) (Failure, bool) {
	if cause == nil {
		return Failure{}, false
	}
	if reason, ok := errors.AsType[receive.Failure](cause); ok {
		if code, known := classifyReceiveCode(reason.Code); known {
			return Failure{Code: code, Fault: transportFault}, true
		}
		if reason.Cause != nil {
			cause = reason.Cause
		}
	}
	if f, ok := classifyRecoveryOutcome(cause); ok {
		return withFallbackFault(f, transportFault), true
	}
	if f, ok := classifyTransportError(cause); ok {
		return withFallbackFault(f, transportFault), true
	}
	if boundary, ok := errors.AsType[*transferfault.BoundaryError](cause); ok && boundary != nil &&
		boundary.Fault().Valid() && !receive.IsTerminalSessionTransportFault(boundary.Fault()) {
		if f, known := FailureFromFault(boundary.Fault()); known {
			return f, true
		}
	}
	if f, ok := classifyNetworkSentinelError(cause); ok {
		return withFallbackFault(f, transportFault), true
	}
	if f, ok := classifyNetworkStdlibError(cause); ok {
		return withFallbackFault(f, transportFault), true
	}
	return Failure{}, false
}

func withFallbackFault(failure Failure, fallback transferfault.Fault) Failure {
	if !failure.Fault.Valid() {
		failure.Fault = fallback
	}
	return failure
}

func classifyReceiveCode(code receive.FailureCode) (FailureCode, bool) {
	switch code {
	case receive.FailureInvalidInput:
		return FailureInvalidInput, true
	case receive.FailureCapabilityInvalid:
		return FailureCapabilityInvalid, true
	case receive.FailureOutputContract, receive.FailureOutputOwnership:
		return FailureOutputFailed, true
	case receive.FailureOutputOperationAlreadyRunning:
		return FailureOutputOperationAlreadyRunning, true
	case receive.FailureOutputNeedsAttention:
		return FailureOutputNeedsAttention, true
	case receive.FailureRetainedOutputMissing:
		return FailureRetainedOutputMissing, true
	case receive.FailurePeerConfiguration, receive.FailurePeerNegotiation,
		receive.FailurePeerSignaling, receive.FailurePeerStopped:
		return FailureDirectUnavailable, true
	case receive.FailurePeerSessionProtocol:
		return FailureSessionFailed, true
	case receive.FailureShareStopped:
		return FailureShareStopped, true
	case receive.FailureUnexpected:
		return FailureUnexpected, true
	default:
		return "", false
	}
}

func classifyOutputDiagnostic(cause error, diagnostic output.FailureDiagnostic) (Failure, bool) {
	if errors.Is(cause, output.ErrBusy) {
		return Failure{Code: FailureOutputBusy}, true
	}
	if diagnostic.Stage == output.FailureDestinationBinding && !errors.Is(cause, transfer.ErrInvalidOutputBinding) {
		return destinationBindingFailure(diagnostic), true
	}
	if diagnostic.Fault.Valid() {
		return FailureFromFault(diagnostic.Fault)
	}
	return Failure{}, false
}

func destinationBindingFailure(diagnostic output.FailureDiagnostic) Failure {
	reason := diagnostic.DestinationBinding
	if reason == 0 {
		if oc, ok := diagnostic.Fault.OutputCode(); ok {
			switch oc {
			case transferfault.OutputUnsupportedFilesystem:
				reason = DestinationBindingUnsupportedFilesystem
			case transferfault.OutputNoSpace:
				reason = DestinationBindingNoSpace
			}
		}
	}
	return Failure{
		Code:               FailureDestinationBinding,
		DestinationBinding: reason,
		Fault:              diagnostic.Fault,
	}
}

// FailureFromFault converts a normalized core transfer fault into an engine Failure.
func FailureFromFault(fault transferfault.Fault) (Failure, bool) {
	if !fault.Valid() {
		return Failure{}, false
	}
	if fault.SourceChanged() {
		return Failure{Code: FailureSourceChanged, Fault: fault}, true
	}
	var code FailureCode
	switch fault.Domain() {
	case transferfault.DomainSource:
		code = FailureSourceUnavailable
	case transferfault.DomainCatalog:
		code = FailureCatalogUnavailable
	case transferfault.DomainSession:
		code = FailureSessionFailed
	case transferfault.DomainOutput:
		oc, _ := fault.OutputCode()
		switch oc {
		case transferfault.OutputFileAlreadyActive:
			code = FailureOutputBusy
		case transferfault.OutputNoSpace:
			code = FailureOutputNoSpace
		default:
			code = FailureOutputFailed
		}
	case transferfault.DomainCheckpoint:
		kc, _ := fault.CheckpointCode()
		if kc == transferfault.CheckpointBusy {
			code = FailureOutputBusy
		} else {
			code = FailureCheckpointFailed
		}
	default:
		return Failure{}, false
	}
	return Failure{Code: code, Fault: fault}, true
}
