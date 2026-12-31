package networkdoctor

import (
	"slices"

	"github.com/windshare/windshare/connectivity/proxyroute"
)

// RelayScope bounds the evidence even when discovery produces no targets.
// Diagnostics never bootstrap community peers or start standby waves.
type RelayScope string

const (
	EnabledSavedOnly        RelayScope = "enabled_saved"
	SavedAndInitialOfficial RelayScope = "enabled_saved_and_initial_official"
)

type Report struct {
	RelayScope RelayScope `json:"relay_scope,omitempty"`
	Addresses  []Address  `json:"addresses"`
	Active     bool       `json:"active"`
	Checks     []Check    `json:"checks,omitempty"`
}

// A failed probe is a completed observation. Only an inspection error means
// the command itself could not gather the requested evidence.
func (r Report) HasErrors() bool {
	return slices.ContainsFunc(r.Checks, func(c Check) bool { return c.Status == InspectionError })
}

type Status string

const (
	Passed          Status = "passed"
	Failed          Status = "failed"
	Skipped         Status = "skipped"
	InspectionError Status = "error"
)

type Kind string

const (
	Inspection Kind = "inspection"
	Interfaces Kind = "interfaces"
	Settings   Kind = "settings"
	Directory  Kind = "directory"
	UDP        Kind = "udp_bind"
	TCP        Kind = "tcp_listen"
	STUN       Kind = "stun"
	Relay      Kind = "relay_websocket"
)

type Reason string

const (
	SnapshotUnavailable    Reason = "snapshot_unavailable"
	SettingsUnavailable    Reason = "settings_unavailable"
	SettingsInvalid        Reason = "settings_invalid"
	NetworkInvalid         Reason = "invalid_network_configuration"
	TrustStateUnreadable   Reason = "trust_state_unreadable"
	TrustStateInvalid      Reason = "trust_state_invalid"
	DirectoryUnavailable   Reason = "directory_unavailable"
	DirectoryExpired       Reason = "directory_expired"
	DirectoryRefreshFailed Reason = "directory_refresh_failed"
	DirectoryRejected      Reason = "directory_rejected"
	NoCandidate            Reason = "no_candidate"
	NoSTUN                 Reason = "no_stun"
	NoRelayProbeTarget     Reason = "no_relay_probe_target"
	NoEnabledRelay         Reason = "no_enabled_relay"
	UDPUnavailable         Reason = "udp_unavailable"
	Canceled               Reason = "canceled"
	TimedOut               Reason = "timeout"
	DNSFailed              Reason = "dns_failed"
	TCPFailed              Reason = "tcp_failed"
	TLSFailed              Reason = "tls_failed"
	PermissionDenied       Reason = "permission_denied"
	Unreachable            Reason = "unreachable"
	ProxyAuth              Reason = Reason(proxyroute.Authentication)
	ProxyCertificate       Reason = Reason(proxyroute.Certificate)
	ProxyConfig            Reason = Reason(proxyroute.Configuration)
	ProxyConnection        Reason = Reason(proxyroute.Connection)
	ProxyDNSFailed         Reason = "proxy_dns_failed"
	WebSocketFailed        Reason = "websocket_failed"
	WebSocketRejected      Reason = "websocket_rejected"
	WebSocketRouteMissing  Reason = "websocket_route_missing"
)

type Source string

const (
	SavedRelay    Source = "configured"
	OfficialRelay Source = "official"
	DirectorySTUN Source = "directory"
	BuiltinSTUN   Source = "builtin"
)

type Check struct {
	Kind   Kind   `json:"kind"`
	Status Status `json:"status"`
	Reason Reason `json:"reason,omitempty"`
	Target string `json:"target,omitempty"`
	Source Source `json:"source,omitempty"`
	// One-based position in the saved profiles, including disabled entries.
	ProfileNumber int `json:"profile_number,omitempty"`
	// A CONNECT rejection occurs before the relay can return an HTTP status.
	ProxyStatus int    `json:"proxy_status,omitempty"`
	HTTPStatus  int    `json:"http_status,omitempty"`
	Local       string `json:"local,omitempty"`
	DurationMS  int64  `json:"duration_ms,omitempty"`
}

func inspectionError(kind Kind, reason Reason) Check {
	return Check{Kind: kind, Status: InspectionError, Reason: reason}
}

func skipped(kind Kind, reason Reason) Check {
	return Check{Kind: kind, Status: Skipped, Reason: reason}
}
