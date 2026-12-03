// Package desktop owns application-lifetime sharing and its authenticated local control endpoint.
package desktop

import (
	"encoding/json"
	"errors"

	"github.com/windshare/windshare/engine"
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

type Failure struct {
	Code               string                     `json:"code"`
	Message            string                     `json:"message"`
	EngineCode         string                     `json:"engine_code,omitempty"`
	SourcePath         string                     `json:"source_path,omitempty"`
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
}

func (s Snapshot) active() bool {
	if s.Setup.busy() || s.Account.busy() || (s.SuperShareRedemption != nil && s.SuperShareRedemption.State == redemptionRunning) {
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
		result.SourcePath = described.SourcePath
		if described.SelectionCollision != nil {
			collision := *described.SelectionCollision
			result.SelectionCollision = &collision
		}
	}
	return result
}
func (m Message) bytes() ([]byte, error) { return json.Marshal(m) }
