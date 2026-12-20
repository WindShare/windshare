// Package networkconfig describes application-injected network and frontend trust.
package networkconfig

import (
	"time"

	"github.com/windshare/windshare/engine/account"
	"github.com/windshare/windshare/engine/networkdirectory"
)

// CommunityDiscoveryMode controls background community peer discovery and warming.
type CommunityDiscoveryMode uint8

const (
	// CommunityDiscoveryFull runs periodic peer pulls, relay/STUN warming,
	// and owned-relay eligibility observation when configured.
	CommunityDiscoveryFull CommunityDiscoveryMode = iota
	// CommunityDiscoverySTUNFallback skips speculative community pulls while a
	// signed directory supplies STUN, and warms host-only community STUN
	// endpoints if the directory is unprovisioned, expired, or lacks STUN.
	CommunityDiscoverySTUNFallback
	// CommunityDiscoveryDisabled disables background community peer pulls,
	// warming, and owned-relay observation.
	CommunityDiscoveryDisabled
)

// BackgroundPolicy separates optional background maintenance loops from
// network trust and identity fields on Config. The zero value enables full
// long-lived host behavior.
type BackgroundPolicy struct {
	// SkipFrontendProbes disables background HEAD health checks on LinkHost
	// and BackupEntry while preserving their identity for link formatting
	// and alias eligibility.
	SkipFrontendProbes bool
	// SkipAccountService skips constructing the official account service when
	// a caller never shares through official directory relays.
	SkipAccountService bool
	// CommunityDiscovery controls background community discovery and warming.
	CommunityDiscovery CommunityDiscoveryMode
}

type Config struct {
	CommunitySettingsPath    string
	CommunityPaused          func()
	BootstrapNodes           []string
	Authority                *account.Config
	Directory                networkdirectory.Config
	LinkHost                 string
	BackupEntry              string
	GlobalPairCoversMainland bool
	Background               BackgroundPolicy
}

type Candidate struct {
	Source        string
	URL           string
	Alias         string
	Configured    bool
	CooldownUntil time.Time
	ServerRetryAt time.Time
}

type Filter struct{ Endpoint, Reason string }
type Decision struct {
	DirectoryGeneration uint64
	DirectorySerial     uint64
	NetworkGeneration   string
	ConfiguredOnly      bool
	CooldownFallback    bool
	Candidates          []Candidate
	Filters             []Filter
	FrontendReason      string
}
