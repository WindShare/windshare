// Package networkconfig describes application-injected network and frontend trust.
package networkconfig

import (
	"time"

	"github.com/windshare/windshare/engine/account"
	"github.com/windshare/windshare/engine/networkdirectory"
)

type Config struct {
	CommunitySettingsPath string
	CommunityPaused       func()
	BootstrapNodes        []string
	// DisableCommunity turns off the entire community subsystem—peer
	// discovery, local community-peers.json cache loading, warming, foreground
	// Plan() community relay selection and bootstrap, Unavailability()
	// community fallback, community STUN, owned-relay eligibility observation,
	// and runtime RelaySettingsChanged community pause notices—while leaving
	// CommunitySettingsPath and BootstrapNodes intact.
	DisableCommunity bool
	Authority        *account.Config
	Directory        networkdirectory.Config
	LinkHost         string
	BackupEntry      string
	PairingURL       string
	// SkipFrontendProbes disables background HEAD health checks on LinkHost
	// and BackupEntry while preserving their identity for link formatting
	// and alias eligibility.
	SkipFrontendProbes       bool
	GlobalPairCoversMainland bool
}

type Candidate struct {
	Source        string
	URL           string
	Alias         string
	Configured    bool
	CooldownUntil time.Time
	ServerRetryAt time.Time
}

// PublishedRoutes owns the selected hints and the decision that produced
// them. Route selection never needs access to the share's read secret.
type PublishedRoutes struct {
	Relays      []string
	NodeAliases []string
	Candidates  []Candidate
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
