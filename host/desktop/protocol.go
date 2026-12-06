// Package desktop owns application-lifetime sharing and its authenticated local control endpoint.
package desktop

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"path"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/recovery"
	"github.com/windshare/windshare/engine/relayconfig"
)

const ProtocolVersion = 1

type Request struct {
	SuperShare         *SuperShareInput `json:"supershare,omitempty"`
	ID                 string           `json:"id"`
	Command            string           `json:"command"`
	SourceOperationID  string           `json:"source_operation_id,omitempty"`
	OperationID        string           `json:"operation_id,omitempty"`
	TaskID             string           `json:"task_id,omitempty"`
	Relays             []string         `json:"relays,omitempty"`
	RelayURL           string           `json:"relay_url,omitempty"`
	Paths              []string         `json:"paths,omitempty"`
	Setup              *SetupInput      `json:"setup,omitempty"`
	SetupID            string           `json:"setup_id,omitempty"`
	Account            *AccountInput    `json:"account,omitempty"`
	AccountViewVisible *bool            `json:"account_view_visible,omitempty"`
	SenderTrace        *bool            `json:"sender_trace,omitempty"`
	Receive            *ReceiveInput    `json:"receive,omitempty"`
}

type ReceiveInput struct {
	URL                 string   `json:"url,omitempty"`
	SeparateKey         string   `json:"separate_key,omitempty"`
	Connectivity        string   `json:"connectivity,omitempty"`
	SessionID           string   `json:"session_id,omitempty"`
	DirectoryID         string   `json:"directory_id,omitempty"`
	Name                string   `json:"name,omitempty"`
	BreadcrumbIndex     *int     `json:"breadcrumb_index,omitempty"`
	PageIndex           uint32   `json:"page_index,omitempty"`
	ForceRefresh        bool     `json:"force_refresh,omitempty"`
	Retry               bool     `json:"retry,omitempty"`
	Destination         string   `json:"destination,omitempty"`
	SelectionMode       string   `json:"selection_mode,omitempty"`
	DefaultSelected     bool     `json:"default_selected,omitempty"`
	Paths               []string `json:"paths,omitempty"`
	IncludeDirectoryIDs []string `json:"include_directory_ids,omitempty"`
	IncludeFileIDs      []string `json:"include_file_ids,omitempty"`
	ExcludeDirectoryIDs []string `json:"exclude_directory_ids,omitempty"`
	ExcludeFileIDs      []string `json:"exclude_file_ids,omitempty"`
	DisplayName         string   `json:"display_name,omitempty"`
	DisplayKind         string   `json:"display_kind,omitempty"`
}

type ReceiveSessionState string

const (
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
	SessionID        string              `json:"session_id"`
	State            ReceiveSessionState `json:"state"`
	ShareID          string              `json:"share_id,omitempty"`
	Connectivity     string              `json:"connectivity,omitempty"`
	ShareInstance    string              `json:"share_instance,omitempty"`
	SyntheticRoot    string              `json:"synthetic_root,omitempty"`
	ContentPath      string              `json:"content_path,omitempty"`
	Breadcrumbs      []ReceiveBreadcrumb `json:"breadcrumbs,omitempty"`
	CurrentDirectory string              `json:"current_directory,omitempty"`
	PageIndex        uint32              `json:"page_index"`
	PageCount        uint32              `json:"page_count"`
	RootLoaded       bool                `json:"root_loaded,omitempty"`
	BrowseLoading    *BrowseLoadingView  `json:"browse_loading,omitempty"`
	OmittedCount     uint64              `json:"omitted_count,omitempty"`
	Entries          []ReceiveEntryView  `json:"entries,omitempty"`
	SingleFile       *ReceiveEntryView   `json:"single_file,omitempty"`
	PageError        *ReceivePageError   `json:"page_error,omitempty"`
	Error            *Failure            `json:"error,omitempty"`
}

func (v *ReceiveSessionView) busy() bool {
	if v == nil {
		return false
	}
	return v.BrowseLoading != nil || v.State == ReceiveSessionConnecting || v.State == ReceiveSessionReconnecting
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

type ReceiveItemFailureView struct {
	Path string `json:"path"`
	Kind string `json:"kind"`
}

// ReceiveContinuation models whether this specific transfer can continue or
// restart using its share link. ShareStopped is share-wide, ReopenNeeded is
// process-session attachment, and SourceChanged is scoped strictly to this
// transfer's remaining items (sibling items on the same link remain usable).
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

type ReceiveView struct {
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
	RestartReusableBytes uint64                   `json:"restart_reusable_bytes,omitempty"`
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
	DestinationBinding string                     `json:"destination_binding,omitempty"`
	RetryAfterMs       int64                      `json:"retry_after_ms,omitempty"`
	SourcePath         string                     `json:"source_path,omitempty"`
	SourceInvalidName  *SourceInvalidName         `json:"source_invalid_name,omitempty"`
	SelectionCollision *engine.SelectionCollision `json:"selection_collision,omitempty"`
	ConfigFailure      *ConfigFailure             `json:"config_failure,omitempty"`
}

type SourceOmission struct {
	Name   string `json:"name"`
	Reason string `json:"reason"`
	Detail string `json:"detail,omitempty"`
}

type SourceOmissions struct {
	Count   uint64           `json:"count"`
	Samples []SourceOmission `json:"samples,omitempty"`
}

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

type Share struct {
	OperationID   string                     `json:"operation_id"`
	TaskID        string                     `json:"task_id,omitempty"`
	CreatedAt     int64                      `json:"created_at_ms"`
	State         ShareState                 `json:"state"`
	URL           string                     `json:"url,omitempty"`
	BackupURL     string                     `json:"backup_url,omitempty"`
	Selection     *Selection                 `json:"selection,omitempty"`
	Relay         *RelayAvailability         `json:"relay,omitempty"`
	Omissions     *SourceOmissions           `json:"omissions,omitempty"`
	Result        *Completion                `json:"result,omitempty"`
	Error         *Failure                   `json:"error,omitempty"`
	Blocking      *CreationBlock             `json:"blocking,omitempty"`
	Authorization *engine.ShareAuthorization `json:"authorization,omitempty"`
}

type RelayAvailability struct {
	Available uint32 `json:"available"`
	Total     uint32 `json:"total"`
	EverReady bool   `json:"ever_ready"`
	Terminal  uint32 `json:"terminal"`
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
	SuperShareRedemption *SuperShareRedemption   `json:"supershare_redemption,omitempty"`
	SessionID            string                  `json:"session_id"`
	Revision             uint64                  `json:"revision"`
	Shares               []Share                 `json:"shares"`
	Preferences          relayconfig.Preferences `json:"preferences"`
	Setup                SetupView               `json:"setup"`
	SenderTrace          SenderTraceState        `json:"sender_trace"`
	Account              *AccountView            `json:"account,omitempty"`
	ReceiveSession       *ReceiveSessionView     `json:"receive_session,omitempty"`
	Receives             []ReceiveView           `json:"receives"`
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

type Message struct {
	Version  int       `json:"version"`
	ID       string    `json:"id,omitempty"`
	Snapshot *Snapshot `json:"snapshot,omitempty"`
	Error    *Failure  `json:"error,omitempty"`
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
	return result
}
func (m Message) bytes() ([]byte, error) { return json.Marshal(m) }

const (
	receiveSelectionAll   = "all"
	receiveSelectionPaths = "paths"
	receiveSelectionNodes = "nodes"
)

func buildReceiveSelection(input *ReceiveInput) ([]string, *transfer.SelectionRules, error) {
	mode := strings.TrimSpace(input.SelectionMode)
	switch mode {
	case "", receiveSelectionAll:
		return nil, nil, nil
	case receiveSelectionPaths:
		if len(input.Paths) == 0 {
			return nil, nil, errors.New("paths selection requires at least one path")
		}
		if _, err := transfer.NewPathSelectionRules(input.Paths); err != nil {
			return nil, nil, err
		}
		return append([]string(nil), input.Paths...), nil, nil
	case receiveSelectionNodes:
		overrides, err := decodeNodeSelectionOverrides(input)
		if err != nil {
			return nil, nil, err
		}
		rules, err := transfer.NewSelectionRules(input.DefaultSelected, overrides)
		if err != nil {
			return nil, nil, err
		}
		if !rules.HasSelection() {
			return nil, nil, errors.New("nodes selection must select at least one item")
		}
		return nil, &rules, nil
	default:
		return nil, nil, errors.New("unsupported selection_mode")
	}
}

func decodeNodeSelectionOverrides(input *ReceiveInput) ([]transfer.SelectionOverride, error) {
	total := len(input.IncludeDirectoryIDs) + len(input.IncludeFileIDs) +
		len(input.ExcludeDirectoryIDs) + len(input.ExcludeFileIDs)
	overrides := make([]transfer.SelectionOverride, 0, total)
	for _, group := range []struct {
		ids      []string
		selected bool
	}{
		{input.IncludeDirectoryIDs, true},
		{input.ExcludeDirectoryIDs, false},
	} {
		for _, raw := range group.ids {
			id, err := decodeDirectoryID(raw)
			if err != nil {
				return nil, err
			}
			overrides = append(overrides, transfer.SelectionOverride{DirectoryID: id, Selected: group.selected})
		}
	}
	for _, group := range []struct {
		ids      []string
		selected bool
	}{
		{input.IncludeFileIDs, true},
		{input.ExcludeFileIDs, false},
	} {
		for _, raw := range group.ids {
			id, err := decodeFileID(raw)
			if err != nil {
				return nil, err
			}
			overrides = append(overrides, transfer.SelectionOverride{FileID: id, Selected: group.selected})
		}
	}
	return overrides, nil
}

func receiveNeedsNewLinkError() error {
	return requestError{
		code: "receive_needs_new_link",
		err:  errors.New("changed items cannot be finished from this link; ask the sender for a new link"),
	}
}

func receiveAlreadyRunningError() error {
	return requestError{
		code:       "output_operation_already_running",
		engineCode: engine.FailureOutputOperationAlreadyRunning,
		err:        errors.New("this download is already running in this folder"),
	}
}

func receiveNeedsAttentionError() error {
	return requestError{
		code:       "output_needs_attention",
		engineCode: engine.FailureOutputNeedsAttention,
		err:        errors.New("existing unfinished data in the save folder needs cleanup before continuing"),
	}
}

func isShareStoppedError(err error) bool {
	if err == nil {
		return false
	}
	described, ok := engine.DescribeFailure(err)
	return ok && described.Code == engine.FailureShareStopped
}

const (
	receiveAttentionCleanupPending = "cleanup_pending"
	receiveAttentionNeedsAttention = "needs_attention"
)

func retainedAttentionCode(state recovery.OperationState, reason recovery.AttentionReason) string {
	if state == recovery.OperationCleanupPending {
		return receiveAttentionCleanupPending
	}
	if reason != "" {
		return string(reason)
	}
	return receiveAttentionNeedsAttention
}

func receiveDiscardAttention(report recovery.DiscardReport) string {
	switch report.Status {
	case recovery.DiscardCleanupPending:
		return receiveAttentionCleanupPending
	case recovery.DiscardNeedsAttention:
		if report.Attention != "" {
			return string(report.Attention)
		}
		return receiveAttentionNeedsAttention
	default:
		return ""
	}
}

func projectBlockedItemViews(blockedItems []recovery.BlockedItem) ([]ReceiveItemFailureView, uint64) {
	if len(blockedItems) == 0 {
		return nil, 0
	}
	limit := min(len(blockedItems), maxReceiveItemFailureViews)
	items := make([]ReceiveItemFailureView, 0, limit)
	for _, blocked := range blockedItems[:limit] {
		items = append(items, ReceiveItemFailureView{
			Path: blocked.ArtifactPath,
			Kind: blocked.Reason.String(),
		})
	}
	var omitted uint64
	if len(blockedItems) > limit {
		omitted = uint64(len(blockedItems) - limit)
	}
	return items, omitted
}

func discardReportFailure(report recovery.DiscardReport) *Failure {
	switch report.Status {
	case recovery.DiscardCleanupPending:
		return &Failure{
			Code:       "discard_cleanup_pending",
			EngineCode: string(engine.FailureOutputNeedsAttention),
			Message:    "partial data cleanup did not finish",
		}
	default:
		return &Failure{
			Code:       "discard_needs_attention",
			EngineCode: string(engine.FailureOutputNeedsAttention),
			Message:    "retained data needs attention before it can be discarded",
		}
	}
}

func isMissingRetainedRootError(err error) bool {
	if errors.Is(err, fs.ErrNotExist) {
		return true
	}
	described, ok := engine.DescribeFailure(err)
	return ok && described.Code == engine.FailureDestinationBinding &&
		described.DestinationBinding == engine.DestinationBindingNotFound
}

func canonicalReceiveSelection(only []string, selection *transfer.SelectionRules) transfer.SelectionRules {
	if selection != nil {
		return *selection
	}
	if len(only) > 0 {
		rules, _ := transfer.NewPathSelectionRules(only)
		return rules
	}
	rules, _ := transfer.NewSelectionRules(true, nil)
	return rules
}

func parseConnectivityOrDefault(raw string) (engine.ConnectivityPolicy, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return engine.ConnectivityAuto, nil
	}
	return engine.ParseConnectivityPolicy(trimmed)
}

func classifyReceiveLinkError(err error) error {
	switch {
	case errors.Is(err, engine.ErrReceiveKeyRequired):
		return requestError{code: "receive_key_required", err: err}
	case errors.Is(err, engine.ErrInvalidReceiveKey):
		return requestError{code: "invalid_receive_key", err: err}
	case errors.Is(err, engine.ErrReceiveKeyMismatch):
		return requestError{code: "receive_key_mismatch", err: err}
	case errors.Is(err, engine.ErrReceiveKeyConflict):
		return requestError{code: "receive_key_conflict", err: err}
	default:
		return requestError{code: "invalid_receive_link", err: err}
	}
}

func encodeIdentity(raw []byte) string {
	return hex.EncodeToString(raw)
}

func decodeDirectoryID(raw string) (catalog.DirectoryID, error) {
	bytes, err := hex.DecodeString(strings.TrimSpace(raw))
	if err != nil {
		return catalog.DirectoryID{}, errors.New("invalid directory_id hex")
	}
	return catalog.DirectoryIDFromBytes(bytes)
}

func decodeFileID(raw string) (catalog.FileID, error) {
	bytes, err := hex.DecodeString(strings.TrimSpace(raw))
	if err != nil {
		return catalog.FileID{}, errors.New("invalid file_id hex")
	}
	return catalog.FileIDFromBytes(bytes)
}

func sameDestinationRoot(left, right string) bool {
	l, r := filepath.Clean(left), filepath.Clean(right)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(l, r)
	}
	return l == r
}

func parseOptionalConnectivity(input *ReceiveInput) (engine.ConnectivityPolicy, bool, error) {
	if input == nil || strings.TrimSpace(input.Connectivity) == "" {
		return 0, false, nil
	}
	parsed, err := parseConnectivityOrDefault(input.Connectivity)
	if err != nil {
		return 0, false, requestError{code: "invalid_connectivity", err: err}
	}
	return parsed, true, nil
}

func resolveReceiveDisplayMeta(input *ReceiveInput, rec *receiveSessionRecord, only []string) (name, kind string) {
	name = strings.TrimSpace(input.DisplayName)
	kind = strings.TrimSpace(input.DisplayKind)
	if name == "" {
		switch {
		case len(only) == 1:
			name = path.Base(only[0])
		case len(only) > 1:
			name = path.Base(only[0])
		case rec != nil && rec.singleFile != nil:
			name = rec.singleFile.Name
		case rec != nil && len(rec.breadcrumbs) == 1 && rec.breadcrumbs[0].Name != "":
			name = rec.breadcrumbs[0].Name
		case rec != nil && len(rec.breadcrumbs) == 1 && len(rec.entries) == 1:
			name = rec.entries[0].Name
		default:
			name = "Shared files"
		}
	}
	if kind == "" {
		switch {
		case strings.TrimSpace(input.SelectionMode) == receiveSelectionNodes:
			kind = "selection"
		case len(only) > 1:
			kind = "selection"
		case len(only) == 1:
			kind = "file"
		case rec != nil && rec.singleFile != nil:
			kind = "file"
		default:
			kind = "directory"
		}
	}
	return name, kind
}
