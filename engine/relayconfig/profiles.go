package relayconfig

import (
	"errors"
	"fmt"
	"slices"

	"github.com/windshare/windshare/core/networkendpoint"
	"github.com/windshare/windshare/engine/relayprofile"
)

type RelayView struct {
	URL             string `json:"url"`
	Enabled         bool   `json:"enabled"`
	ConsoleURL      string `json:"console_url,omitempty"`
	OfferedFrontend string `json:"offered_frontend,omitempty"`
}

func (r RelayView) NeedsReauthorization() bool { return ambiguousRelayPath(r.URL) }

// A disabled but usable relay still offers a simpler way to start sharing.
func (c Config) AllRelaysNeedReauthorization() bool {
	for _, profile := range c.Profiles {
		if !ambiguousRelayPath(profile.PublicURL) {
			return false
		}
	}
	return len(c.Profiles) > 0
}

type Preferences struct {
	CommunityNotice uint64      `json:"community_notice,omitempty"`
	CommunityNodes  bool        `json:"community_nodes"`
	Mode            string      `json:"mode"`
	Frontend        string      `json:"frontend"`
	CustomFrontend  bool        `json:"custom_frontend"`
	Relays          []RelayView `json:"relays"`
	AtCapacity      bool        `json:"at_capacity"`
}

// HasEnabledRelay reports whether at least one saved relay in the view is
// enabled for new shares.
func (p Preferences) HasEnabledRelay() bool {
	return slices.ContainsFunc(p.Relays, func(relay RelayView) bool { return relay.Enabled })
}

// ValidateRelaySwitch requires the exact saved choice shown to the user.
// A one-share override neither uses a default slot nor requires one to be free.
func (p Preferences) ValidateRelaySwitch(address string) error {
	index := slices.IndexFunc(p.Relays, func(relay RelayView) bool { return relay.URL == address })
	if index < 0 {
		return preferenceError{message: "choose a saved relay"}
	}
	if p.Relays[index].NeedsReauthorization() {
		return ErrRelayReauthorization
	}
	return nil
}

const (
	Automatic = "automatic"
	Selected  = "selected"
)

var (
	// ErrRelayIdentityChanged reports that an enrolled relay advertised a
	// different node identity than the saved credential expects.
	ErrRelayIdentityChanged = errors.New("enrolled relay identity changed")
	// ErrProfileLimitReached reports that the saved profile table is full.
	ErrProfileLimitReached = fmt.Errorf("limit of %d relay profiles reached", MaximumProfiles)
	// ErrInvalidPreference reports an invalid interactive relay preference edit.
	ErrInvalidPreference = errors.New("invalid sharing preference")
)

type preferenceError struct{ message string }

func (err preferenceError) Error() string        { return err.message }
func (err preferenceError) Is(target error) bool { return target == ErrInvalidPreference }

func matchesDialURL(address, dialURL string) bool {
	endpoint, err := networkendpoint.NormalizeRelay(address)
	return err == nil && endpoint.DialURL == dialURL
}

func (c Config) enabledIndexByDialURL(dialURL string) int {
	return slices.IndexFunc(c.ActiveRelays, func(url string) bool { return matchesDialURL(url, dialURL) })
}

func (c Config) profileIndexByDialURL(dialURL string) int {
	return slices.IndexFunc(c.Profiles, func(p relayprofile.Candidate) bool { return matchesDialURL(p.PublicURL, dialURL) })
}

func (c Config) enabledIndex(address string) int {
	endpoint, err := networkendpoint.NormalizeRelay(address)
	if err != nil {
		return -1
	}
	return c.enabledIndexByDialURL(endpoint.DialURL)
}

// ProfileNumber identifies a saved mount in relay list order without exposing
// its path or query. Zero means the address is not saved.
func (c Config) ProfileNumber(address string) int {
	return c.profileIndex(address) + 1
}

func (c Config) profileIndex(address string) int {
	endpoint, err := networkendpoint.NormalizeRelay(address)
	if err != nil {
		return -1
	}
	return c.profileIndexByDialURL(endpoint.DialURL)
}

func (c Config) Preferences(defaultFrontend string) Preferences {
	view := Preferences{CommunityNodes: c.CommunityEnabled(), Mode: Automatic, Frontend: c.FrontURL, CustomFrontend: c.FrontURL != "", Relays: []RelayView{}}
	if c.ConfiguredOnly {
		view.Mode = Selected
	}
	if view.Frontend == "" {
		view.Frontend = defaultFrontend
	}
	view.AtCapacity = len(c.ActiveRelays) == relayprofile.MaximumEndpoints
	for _, p := range c.Profiles {
		view.Relays = append(view.Relays, RelayView{URL: p.PublicURL, Enabled: c.enabledIndex(p.PublicURL) >= 0,
			ConsoleURL: p.ConsoleURL, OfferedFrontend: p.OfferedFrontend})
	}
	return view
}

// CredentialProfile updates only the secret for an existing endpoint. A manual
// credential carries no discovery metadata and cannot withdraw a published capability.
func (c Config) CredentialProfile(address, key string) relayprofile.Candidate {
	p := relayprofile.Candidate{PublicURL: address}
	if index := c.profileIndex(address); index >= 0 && !ambiguousRelayPath(c.Profiles[index].PublicURL) {
		p = c.Profiles[index]
	}
	p.AccessKey = key
	p.Role = relayprofile.Service
	return p
}

// RefreshMetadata preserves the device identity across capability rediscovery.
func (c Config) RefreshMetadata(p relayprofile.Candidate) (Config, error) {
	if i := c.profileIndex(p.PublicURL); i >= 0 {
		previous := c.Profiles[i]
		if ambiguousRelayPath(previous.PublicURL) {
			return Config{}, ErrRelayReauthorization
		}
		if previous.Node.NodeKey != "" && p.Node.NodeKey != previous.Node.NodeKey && previous.AccessKey != "" {
			return Config{}, ErrRelayIdentityChanged
		}
		p.AccessKey, p.Role = previous.AccessKey, previous.Role
	}
	return c.ReplaceIdentity(p)
}

func (c Config) CommunityEnabled() bool { return c.CommunityNodes == nil || *c.CommunityNodes }

func (c Config) ReplaceIdentity(p relayprofile.Candidate) (Config, error) {
	endpoint, err := validateRelayAddress(p.PublicURL)
	if err != nil {
		return Config{}, err
	}
	if err := p.Validate(); err != nil {
		return Config{}, err
	}
	index := c.profileIndexByDialURL(endpoint.DialURL)
	p.PublicURL = networkendpoint.ExplicitRelayBase(p.PublicURL)
	c.Profiles = slices.Clone(c.Profiles)
	if index < 0 {
		if len(c.Profiles) >= MaximumProfiles {
			return Config{}, ErrProfileLimitReached
		}
		c.Profiles = append(c.Profiles, p)
		// Newly added profiles start enabled whenever a slot is available,
		// independently of whether automatic built-in relays are used.
		if len(c.ActiveRelays) < relayprofile.MaximumEndpoints {
			c.ActiveRelays = append(slices.Clone(c.ActiveRelays), p.PublicURL)
		}
	} else {
		c.Profiles[index] = p
	}
	return c, c.Validate()
}

func (c *Config) SetMode(mode string) error {
	switch mode {
	case Automatic:
		c.ConfiguredOnly = false
	case Selected:
		c.ConfiguredOnly = true
	default:
		return preferenceError{message: "choose automatic or selected relay mode"}
	}
	return nil
}

// savedProfileIndex resolves a caller-supplied relay address to its saved
// profile and canonical dial URL. An address that is not a valid relay URL can
// never name a saved profile, so report the address problem instead of
// claiming that the relay is not saved.
func (c Config) savedProfileIndex(address string) (int, string, error) {
	endpoint, err := validateRelayAddress(address)
	if err != nil {
		return -1, "", err
	}
	index := c.profileIndexByDialURL(endpoint.DialURL)
	if index < 0 {
		return -1, "", preferenceError{message: "relay is not saved"}
	}
	return index, endpoint.DialURL, nil
}

func (c *Config) SetEnabled(address string, enabled bool) error {
	index, dialURL, err := c.savedProfileIndex(address)
	if err != nil {
		return err
	}
	active := c.enabledIndexByDialURL(dialURL)
	switch {
	case enabled && ambiguousRelayPath(c.Profiles[index].PublicURL):
		return ErrRelayReauthorization
	case enabled && active < 0:
		if len(c.ActiveRelays) >= relayprofile.MaximumEndpoints {
			return preferenceError{message: fmt.Sprintf("select at most %d relays", relayprofile.MaximumEndpoints)}
		}
		c.ActiveRelays = append(slices.Clone(c.ActiveRelays), c.Profiles[index].PublicURL)
	case !enabled && active >= 0:
		c.ActiveRelays = slices.Delete(slices.Clone(c.ActiveRelays), active, active+1)
	}
	return nil
}

func (c *Config) RemoveRelay(address string) error {
	index, dialURL, err := c.savedProfileIndex(address)
	if err != nil {
		return err
	}
	c.Profiles = slices.Delete(slices.Clone(c.Profiles), index, index+1)
	if active := c.enabledIndexByDialURL(dialURL); active >= 0 {
		c.ActiveRelays = slices.Delete(slices.Clone(c.ActiveRelays), active, active+1)
	}
	return nil
}

type PreferenceEdit struct {
	Action string `json:"action"`
	Value  string `json:"value"`
}

// Apply updates c for a single interactive preference edit. Invalid URL inputs
// return ErrRelayURL or ErrFrontURL directly; preference state and option
// rejections return ErrInvalidPreference.
func (e PreferenceEdit) Apply(c *Config) error {
	switch e.Action {
	case "community_nodes":
		switch e.Value {
		case "on", "off":
			enabled := e.Value == "on"
			c.CommunityNodes = &enabled
			return nil
		default:
			return preferenceError{message: "choose on or off for community nodes"}
		}
	case "mode":
		return c.SetMode(e.Value)
	case "enable", "disable":
		return c.SetEnabled(e.Value, e.Action == "enable")
	case "remove":
		return c.RemoveRelay(e.Value)
	case "frontend":
		if e.Value != "" {
			if err := ValidateFrontURL(e.Value); err != nil {
				return err
			}
		}
		c.FrontURL = e.Value
		return nil
	default:
		return preferenceError{message: "unknown sharing preference"}
	}
}
