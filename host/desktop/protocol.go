// Package desktop owns application-lifetime sharing and its authenticated local control endpoint.
package desktop

import (
	"encoding/json"
	"errors"

	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/relayconfig"
	"github.com/windshare/windshare/engine/relaysetup"
	"github.com/windshare/windshare/host/desktop/internal/filereview"
	"github.com/windshare/windshare/host/desktop/internal/omissions"
	"github.com/windshare/windshare/host/desktop/internal/pickup"
)

const ProtocolVersion = 1

// The row survives a redownload, but permission to lose its old checkpoint does not.
type DiscardIntent struct {
	ReceiveOperationID string                        `json:"receive_operation_id"`
	Policy             receivecontract.DiscardPolicy `json:"policy"`
}

type DiscardPrompt struct {
	RequestID string `json:"request_id"`
	Command   string `json:"command"`
}

type Request struct {
	Pickup             *pickup.Input           `json:"pickup,omitempty"`
	IdleHours          uint8                   `json:"idle_hours,omitempty"`
	ConflictPage       *filereview.PageRequest `json:"conflict_page,omitempty"`
	RestartCheckpoint  string                  `json:"restart_checkpoint,omitempty"`
	Discard            *DiscardIntent          `json:"discard,omitempty"`
	SuperShare         *SuperShareInput        `json:"supershare,omitempty"`
	ID                 string                  `json:"id"`
	Command            string                  `json:"command"`
	SourceOperationID  string                  `json:"source_operation_id,omitempty"`
	OperationID        string                  `json:"operation_id,omitempty"`
	TaskID             string                  `json:"task_id,omitempty"`
	Relays             []string                `json:"relays,omitempty"`
	RelayURL           string                  `json:"relay_url,omitempty"`
	Paths              []string                `json:"paths,omitempty"`
	Setup              *SetupInput             `json:"setup,omitempty"`
	SetupID            string                  `json:"setup_id,omitempty"`
	Account            *AccountInput           `json:"account,omitempty"`
	AccountViewVisible *bool                   `json:"account_view_visible,omitempty"`
	SenderTrace        *bool                   `json:"sender_trace,omitempty"`
	Receive            *ReceiveInput           `json:"receive,omitempty"`
}

type ReceiveInput struct {
	Pickup              *pickup.Claim `json:"pickup,omitempty"`
	URL                 string        `json:"url,omitempty"`
	SeparateKey         string        `json:"separate_key,omitempty"`
	Connectivity        string        `json:"connectivity,omitempty"`
	SessionID           string        `json:"session_id,omitempty"`
	DirectoryID         string        `json:"directory_id,omitempty"`
	Name                string        `json:"name,omitempty"`
	BreadcrumbIndex     *int          `json:"breadcrumb_index,omitempty"`
	PageIndex           uint32        `json:"page_index,omitempty"`
	ForceRefresh        bool          `json:"force_refresh,omitempty"`
	Retry               bool          `json:"retry,omitempty"`
	Destination         string        `json:"destination,omitempty"`
	SelectionMode       string        `json:"selection_mode,omitempty"`
	DefaultSelected     bool          `json:"default_selected,omitempty"`
	Paths               []string      `json:"paths,omitempty"`
	IncludeDirectoryIDs []string      `json:"include_directory_ids,omitempty"`
	IncludeFileIDs      []string      `json:"include_file_ids,omitempty"`
	ExcludeDirectoryIDs []string      `json:"exclude_directory_ids,omitempty"`
	ExcludeFileIDs      []string      `json:"exclude_file_ids,omitempty"`
	DisplayName         string        `json:"display_name,omitempty"`
	DisplayKind         string        `json:"display_kind,omitempty"`
}

type ReceiveSessionState string

const (
	ReceiveSessionPickingUp    ReceiveSessionState = "picking_up"
	ReceiveSessionPickupFailed ReceiveSessionState = "pickup_failed"
	ReceiveSessionNeedsKey     ReceiveSessionState = "needs_key"
	ReceiveSessionConnecting   ReceiveSessionState = "connecting"
	ReceiveSessionConnected    ReceiveSessionState = "connected"
	ReceiveSessionReconnecting ReceiveSessionState = "reconnecting"
	ReceiveSessionStopped      ReceiveSessionState = "stopped"
	ReceiveSessionFailed       ReceiveSessionState = "failed"
)

type ReceiveBreadcrumb struct {
	DirectoryID string `json:"directory_id"`
	Name        string `json:"name"`
}

type ReceiveEntryView struct {
	Kind          string  `json:"kind"`
	NodeID        string  `json:"node_id"`
	Name          string  `json:"name"`
	CanonicalPath string  `json:"canonical_path"`
	Size          *uint64 `json:"size,omitempty"`
	ModifiedAtMs  *int64  `json:"modified_at_ms,omitempty"`
}

type BrowseLoadingView struct {
	DirectoryName     string  `json:"directory_name,omitempty"`
	DiscoveredEntries *uint64 `json:"discovered_entries,omitempty"`
}

// ReceivePageError pairs a directory browse failure with whether retrying the
// same directory target on this share link can plausibly succeed.
type ReceivePageError struct {
	Failure   Failure `json:"failure"`
	Retryable bool    `json:"retryable"`
}

type ReceiveSessionView struct {
	SessionID               string              `json:"session_id"`
	State                   ReceiveSessionState `json:"state"`
	ShareID                 string              `json:"share_id,omitempty"`
	Connectivity            string              `json:"connectivity,omitempty"`
	ShareInstance           string              `json:"share_instance,omitempty"`
	SyntheticRoot           string              `json:"synthetic_root,omitempty"`
	ContentPath             string              `json:"content_path,omitempty"`
	Breadcrumbs             []ReceiveBreadcrumb `json:"breadcrumbs,omitempty"`
	CurrentDirectory        string              `json:"current_directory,omitempty"`
	PageIndex               uint32              `json:"page_index"`
	PageCount               uint32              `json:"page_count"`
	RootLoaded              bool                `json:"root_loaded,omitempty"`
	BrowseLoading           *BrowseLoadingView  `json:"browse_loading,omitempty"`
	OmittedCount            uint64              `json:"omitted_count,omitempty"`
	Entries                 []ReceiveEntryView  `json:"entries,omitempty"`
	SingleFile              *ReceiveEntryView   `json:"single_file,omitempty"`
	SingleFileSourceChanged bool                `json:"single_file_source_changed,omitempty"`
	PageError               *ReceivePageError   `json:"page_error,omitempty"`
	Error                   *Failure            `json:"error,omitempty"`
}

func (v *ReceiveSessionView) busy() bool {
	if v == nil {
		return false
	}
	return v.BrowseLoading != nil || v.State == ReceiveSessionPickingUp || v.State == ReceiveSessionConnecting || v.State == ReceiveSessionReconnecting
}

type ReceiveTransferState string

const (
	ReceiveTransferPreparing    ReceiveTransferState = "preparing"
	ReceiveTransferDownloading  ReceiveTransferState = "downloading"
	ReceiveTransferReconnecting ReceiveTransferState = "reconnecting"
	ReceiveTransferPausing      ReceiveTransferState = "pausing"
	ReceiveTransferPaused       ReceiveTransferState = "paused"
	ReceiveTransferCompleted    ReceiveTransferState = "completed"
	ReceiveTransferPartial      ReceiveTransferState = "partial"
	ReceiveTransferFailed       ReceiveTransferState = "failed"
	ReceiveTransferCancelled    ReceiveTransferState = "cancelled"
)

func (s ReceiveTransferState) active() bool {
	switch s {
	case ReceiveTransferPreparing, ReceiveTransferDownloading, ReceiveTransferReconnecting, ReceiveTransferPausing:
		return true
	default:
		return false
	}
}

type ReceiveItemFailureView = filereview.Item

// ReceiveContinuation models whether this specific transfer can continue or
// restart using its share link. ShareStopped ends this task, ReopenNeeded
// preserves a checkpoint for another session, and SourceChanged disables transfer-row recovery
// when every remaining unfinished item changed on the sender (whole-share
// single-file exhaustion is additionally projected via
// ReceiveSessionView.SingleFileSourceChanged while multi-file sibling items
// remain usable on the same link).
type ReceiveContinuation string

const (
	ReceiveContinuationReady         ReceiveContinuation = "ready"
	ReceiveContinuationReopenNeeded  ReceiveContinuation = "reopen_needed"
	ReceiveContinuationShareStopped  ReceiveContinuation = "share_stopped"
	ReceiveContinuationSourceChanged ReceiveContinuation = "source_changed"
)

func (c ReceiveContinuation) normalized() ReceiveContinuation {
	if c == "" {
		return ReceiveContinuationReady
	}
	return c
}

// cannotContinueOnLink reports when this transfer can no longer resume or
// redownload through the same share link.
func (c ReceiveContinuation) cannotContinueOnLink() bool {
	return c == ReceiveContinuationShareStopped || c == ReceiveContinuationSourceChanged
}

// A retained task can have no measured progress yet. Only an idle inventory
// can prove it is empty, since a new attempt may not have opened its files.
type CheckpointProgress string

const (
	checkpointUnknown CheckpointProgress = ""
	checkpointEmpty   CheckpointProgress = "empty"
	checkpointPresent CheckpointProgress = "present"
)

type ReceiveView struct {
	// Redownload can stop at a confirmation or cleanup error before starting the engine.
	StartedAttempt       uint64                   `json:"started_attempt,omitempty"`
	Attempt              uint64                   `json:"attempt,omitempty"`
	DiscardPrompt        *DiscardPrompt           `json:"discard_prompt,omitempty"`
	OperationID          string                   `json:"operation_id"`
	ReceiveOperationID   string                   `json:"receive_operation_id,omitempty"`
	SessionID            string                   `json:"session_id,omitempty"`
	ShareInstance        string                   `json:"share_instance,omitempty"`
	Retained             bool                     `json:"retained,omitempty"`
	Continuation         ReceiveContinuation      `json:"continuation,omitempty"`
	ExternalRunning      bool                     `json:"external_running,omitempty"`
	Attention            string                   `json:"attention,omitempty"`
	Name                 string                   `json:"name"`
	Kind                 string                   `json:"kind"`
	TargetPath           string                   `json:"target_path,omitempty"`
	Destination          string                   `json:"destination,omitempty"`
	DestinationRoot      string                   `json:"destination_root"`
	DestinationAdjusted  bool                     `json:"destination_adjusted,omitempty"`
	CreatedAt            int64                    `json:"created_at_ms"`
	State                ReceiveTransferState     `json:"state"`
	ContentPath          string                   `json:"content_path,omitempty"`
	DiscoveredFiles      uint64                   `json:"discovered_files"`
	DiscoveredBytes      uint64                   `json:"discovered_bytes"`
	PublishedFiles       uint64                   `json:"published_files"`
	PublishedBytes       uint64                   `json:"published_bytes"`
	CompletedBytes       uint64                   `json:"completed_bytes"`
	PendingResumeBytes   uint64                   `json:"pending_resume_bytes,omitempty"`
	RestartReusableBytes uint64                   `json:"restart_reusable_bytes,omitempty"`
	UnverifiedBytes      uint64                   `json:"unverified_bytes,omitempty"`
	CheckpointProgress   CheckpointProgress       `json:"checkpoint_progress,omitempty"`
	BytesPerSecond       uint64                   `json:"bytes_per_second"`
	DiscoveryComplete    bool                     `json:"discovery_complete"`
	CountersExact        bool                     `json:"counters_exact"`
	SourceOmittedEntries uint64                   `json:"source_omitted_entries,omitempty"`
	HasSourceDrift       bool                     `json:"has_source_drift,omitempty"`
	CanPause             bool                     `json:"can_pause"`
	CanResume            bool                     `json:"can_resume"`
	CanRedownload        bool                     `json:"can_redownload"`
	CanDiscard           bool                     `json:"can_discard"`
	CanDismiss           bool                     `json:"can_dismiss"`
	Error                *Failure                 `json:"error,omitempty"`
	CleanupError         *Failure                 `json:"cleanup_error,omitempty"`
	CleanupScope         string                   `json:"cleanup_scope,omitempty"`
	ConflictPages        filereview.Pages         `json:"conflict_pages,omitzero"`
	ItemFailures         []ReceiveItemFailureView `json:"item_failures,omitempty"`
	OmittedItemFailures  uint64                   `json:"omitted_item_failures,omitempty"`
	NameAdjustmentsCount uint64                   `json:"name_adjustments_count,omitempty"`
}

type ConfigFailure struct {
	Operation string `json:"operation"`
	Kind      string `json:"kind"`
	Origin    string `json:"origin"`
	Path      string `json:"path,omitempty"`
	Field     string `json:"field,omitempty"`
	Member    string `json:"member,omitempty"`
	Reason    string `json:"reason,omitempty"`
	ReasonArg string `json:"reason_arg,omitempty"`
}

type SourceInvalidName struct {
	Reason    string `json:"reason"`
	CodePoint string `json:"code_point,omitempty"`
}

type Failure struct {
	Code               string                     `json:"code"`
	Message            string                     `json:"message"`
	EngineCode         string                     `json:"engine_code,omitempty"`
	ConnectionProblem  string                     `json:"connection_problem,omitempty"`
	DestinationBinding string                     `json:"destination_binding,omitempty"`
	RetryAfterMs       int64                      `json:"retry_after_ms,omitempty"`
	SourcePath         string                     `json:"source_path,omitempty"`
	SourceInvalidName  *SourceInvalidName         `json:"source_invalid_name,omitempty"`
	SelectionCollision *engine.SelectionCollision `json:"selection_collision,omitempty"`
	ConfigFailure      *ConfigFailure             `json:"config_failure,omitempty"`
}

type SourceOmission = omissions.Example
type SourceOmissions = omissions.Summary

type ShareState string

const (
	AwaitingConfiguration ShareState = "awaiting_configuration"
	AwaitingAuthorization ShareState = "awaiting_authorization"
	AwaitingNetwork       ShareState = "awaiting_network"
	Admitting             ShareState = "admitting"
	Preparing             ShareState = "preparing"
	Sharing               ShareState = "sharing"
	Stopping              ShareState = "stopping"
	Finished              ShareState = "finished"
)

// ended reports whether stop or cancel has taken effect on the share (either
// tearing down remote relays in the background or fully settled).
func (s ShareState) ended() bool {
	return s == Stopping || s == Finished
}

type ShareIdle struct {
	Hours     uint8 `json:"hours"`
	CanExtend bool  `json:"can_extend"`
}

// RelayAlternatives keeps an account action available while other relays can
// still publish. A local backoff or pending proof has no server deadline.
type RelayAlternatives struct {
	RetryAtMS int64 `json:"retry_at_ms,omitempty"`
}

type Share struct {
	Pickup            *pickup.View               `json:"pickup,omitempty"`
	RelayAlternatives *RelayAlternatives         `json:"relay_alternatives,omitempty"`
	StartupRetryAtMS  int64                      `json:"startup_retry_at_ms,omitempty"`
	Idle              *ShareIdle                 `json:"idle,omitempty"`
	OperationID       string                     `json:"operation_id"`
	TaskID            string                     `json:"task_id,omitempty"`
	CreatedAt         int64                      `json:"created_at_ms"`
	State             ShareState                 `json:"state"`
	URL               string                     `json:"url,omitempty"`
	BackupURL         string                     `json:"backup_url,omitempty"`
	Selection         *Selection                 `json:"selection,omitempty"`
	Relay             *engine.RelayAvailability  `json:"relay,omitempty"`
	Omissions         *SourceOmissions           `json:"omissions,omitempty"`
	Result            *Completion                `json:"result,omitempty"`
	Error             *Failure                   `json:"error,omitempty"`
	Blocking          *CreationBlock             `json:"blocking,omitempty"`
	Authorization     *engine.ShareAuthorization `json:"authorization,omitempty"`
}

type Selection struct {
	Count uint64        `json:"count"`
	Root  *SelectedRoot `json:"root,omitempty"`
}

type SelectedRoot struct {
	Name     string  `json:"name"`
	Kind     string  `json:"kind"`
	FileSize *uint64 `json:"file_size,omitempty"`
}

type Outcome string

const (
	OutcomeStopped   Outcome = "stopped"
	OutcomeCancelled Outcome = "cancelled"
	OutcomeFailed    Outcome = "failed"
)

type StopReason string

const (
	NoStopReason      StopReason = "none"
	Cancelled         StopReason = "cancelled"
	ShareStopped      StopReason = "share_stopped"
	ShareIdleExpired  StopReason = "share_idle_expired"
	ApplicationClosed StopReason = "application_closed"
)

type Completion struct {
	Outcome      Outcome    `json:"outcome"`
	StopReason   StopReason `json:"stop_reason"`
	Error        string     `json:"error,omitempty"`
	CleanupError string     `json:"cleanup_error,omitempty"`
}

type SenderTraceState string

const (
	SenderTraceUnavailable SenderTraceState = "unavailable"
	SenderTraceOff         SenderTraceState = "off"
	SenderTraceOn          SenderTraceState = "on"
)

type Snapshot struct {
	SuperShareRedemption  *SuperShareRedemption   `json:"supershare_redemption,omitempty"`
	SessionID             string                  `json:"session_id"`
	Revision              uint64                  `json:"revision"`
	Shares                []Share                 `json:"shares"`
	Preferences           relayconfig.Preferences `json:"preferences"`
	Setup                 SetupView               `json:"setup"`
	RelayRecoveryRevision uint64                  `json:"relay_recovery_revision,omitempty"`
	SenderTrace           SenderTraceState        `json:"sender_trace"`
	Account               *AccountView            `json:"account,omitempty"`
	ReceiveSession        *ReceiveSessionView     `json:"receive_session,omitempty"`
	RetainedScanError     *Failure                `json:"retained_scan_error,omitempty"`
	Receives              []ReceiveView           `json:"receives"`
}

func (s Snapshot) active() bool {
	if s.Setup.busy() || s.Account.busy() || s.ReceiveSession.busy() || (s.SuperShareRedemption != nil && s.SuperShareRedemption.State == redemptionRunning) {
		return true
	}
	for _, share := range s.Shares {
		switch share.State {
		case Finished, AwaitingConfiguration, AwaitingNetwork:
		case AwaitingAuthorization:
			if share.TaskID != "" {
				return true
			}
		default:
			return true
		}
	}
	for _, receive := range s.Receives {
		if receive.State.active() && !receive.ExternalRunning {
			return true
		}
	}
	return false
}

// A rejection identifies the blocking row as it was at the decision, even
// when the client receives a newer snapshot before a replayed reply.
type ReceiveBlocker struct {
	ReceiveOperationID string `json:"receive_operation_id,omitempty"`
	TransferID         string `json:"transfer_id"`
	StartedAttempt     uint64 `json:"started_attempt"`
	Revision           uint64 `json:"revision"`
}

// A rejected control request has no asynchronous operation receipt.
type requestError struct {
	blocker    *ReceiveBlocker
	code       string
	engineCode engine.FailureCode
	err        error
}

func (e requestError) Error() string { return e.err.Error() }
func (e requestError) Unwrap() error { return e.err }

type Message struct {
	PickupCode     *pickup.Credential       `json:"pickup_code,omitempty"`
	RelayRecovery  *relaysetup.Recovery     `json:"relay_recovery,omitempty"`
	ConflictPage   []ReceiveItemFailureView `json:"conflict_page,omitempty"`
	Version        int                      `json:"version"`
	ID             string                   `json:"id,omitempty"`
	Snapshot       *Snapshot                `json:"snapshot,omitempty"`
	Error          *Failure                 `json:"error,omitempty"`
	ReceiveBlocker *ReceiveBlocker          `json:"receive_blocker,omitempty"`
	// A new download request can resume a different, already visible transfer.
	DownloadTransferID string `json:"download_transfer_id,omitempty"`
}

// failure builds a host/control-layer error without engine domain classification
// so settings, account, setup, and request errors never inherit transfer fallback codes.
func failure(code string, err error) *Failure {
	result := &Failure{Code: code, Message: errorText(err)}
	if structured := configFailure(code, err); structured != nil {
		result.ConfigFailure = structured
	}
	return result
}

func configFailure(code string, err error) *ConfigFailure {
	if err == nil {
		return nil
	}
	// Only project saved-configuration file access errors into ConfigFailure so
	// interactive relay/frontend form validation and local account file errors stay distinct.
	if !errors.Is(err, relayconfig.ErrEmptyConfigFileEnv) && code != string(blockingSettingsUnavailable) {
		if _, ok := errors.AsType[*relayconfig.ConfigError](err); !ok {
			return nil
		}
	}
	desc, ok := relayconfig.DescribeError(err)
	if !ok {
		return nil
	}
	detail := desc.Detail()
	return &ConfigFailure{
		Operation: desc.Op.String(),
		Kind:      string(desc.Kind),
		Origin:    desc.Origin.String(),
		Path:      desc.UserPath(),
		Field:     detail.Field,
		Member:    detail.Member,
		Reason:    string(detail.Reason),
		ReasonArg: detail.ReasonArg,
	}
}

// engineFailure attaches structured engine classification and source metadata
// at boundaries that actually carry share-engine failures.
func engineFailure(code string, err error) *Failure {
	result := failure(code, err)
	if described, ok := engine.DescribeFailure(err); ok && described.Valid() {
		result.applyEngineFailure(described)
	}
	return result
}

func snapshotFailure(code string, described *engine.Failure) *Failure {
	if described == nil {
		return nil
	}
	result := &Failure{Code: code, Message: string(described.Code)}
	result.applyEngineFailure(*described)
	return result
}

func (result *Failure) applyEngineFailure(described engine.Failure) {
	result.EngineCode = string(described.Code)
	if described.Code == engine.FailureDestinationBinding && described.DestinationBinding.Valid() {
		result.DestinationBinding = described.DestinationBinding.String()
	}
	if described.RetryAfter > 0 {
		result.RetryAfterMs = described.RetryAfter.Milliseconds()
	}
	result.SourcePath = described.SourcePath
	if described.Code == engine.FailureSourceInvalidName && described.SourceInvalidName.Valid() {
		result.SourceInvalidName = &SourceInvalidName{
			Reason:    described.SourceInvalidName.Reason.String(),
			CodePoint: described.SourceInvalidName.CodePoint(),
		}
	}
	if described.SelectionCollision != nil {
		collision := *described.SelectionCollision
		result.SelectionCollision = &collision
	}
}
func (m Message) bytes() ([]byte, error) { return json.Marshal(m) }
