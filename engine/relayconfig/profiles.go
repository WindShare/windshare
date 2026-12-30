package relayconfig

import (
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/windshare/windshare/engine/internal/relaymount"
	"github.com/windshare/windshare/engine/relayprofile"
	v2 "github.com/windshare/windshare/relay/protocol/v2"
)

// DisplayRelayAddress is for validated relay addresses only. Routing queries
// can contain secrets and must not reach diagnostics or terminal output.
func DisplayRelayAddress(address string) string {
	base, _, _ := strings.Cut(address, "?")
	return base
}

// SavedRelayTarget keeps routing queries out of commands and terminal history.
// An address without its query is a different target, never a usable shortcut.
func SavedRelayTarget(address string) string {
	if !strings.Contains(address, "?") {
		return address
	}
	return savedRelayPrefix + revisionDigest(address)[:referenceLength]
}

func (c Config) resolveSavedTarget(target string) (string, error) {
	if !strings.HasPrefix(target, savedRelayPrefix) {
		return target, nil
	}
	for _, profile := range c.Profiles {
		if SavedRelayTarget(profile.PublicURL) == target {
			return profile.PublicURL, nil
		}
	}
	return "", errRelayChanged
}

type RelayView struct {
	URL             string `json:"url"`
	Enabled         bool   `json:"enabled"`
	ConsoleURL      string `json:"console_url,omitempty"`
	OfferedFrontend string `json:"offered_frontend,omitempty"`
}

type Preferences struct {
	Repairs         []MountRepair `json:"repairs,omitempty"`
	CommunityNotice uint64        `json:"community_notice,omitempty"`
	CommunityNodes  bool          `json:"community_nodes"`
	Mode            string        `json:"mode"`
	Frontend        string        `json:"frontend"`
	CustomFrontend  bool          `json:"custom_frontend"`
	Relays          []RelayView   `json:"relays"`
	AtCapacity      bool          `json:"at_capacity"`
}

// HasEnabledRelay reports whether at least one saved relay in the view is
// enabled for new shares.
func (p Preferences) HasEnabledRelay() bool {
	return slices.ContainsFunc(p.Relays, func(relay RelayView) bool { return relay.Enabled })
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

var (
	errRelayChanged          = preferenceError{message: "relay has changed. Review the saved relays again"}
	errRemovalNeedsReference = preferenceError{message: "address matches a paused record. Check relay list for the exact saved URL or relay-… reference. Use mount-… to remove the paused record"}
)

func matchesDialURL(address, dialURL string) bool {
	endpoint, err := v2.NormalizeRelayEndpoint(address)
	return err == nil && endpoint.DialURL == dialURL
}

func (c Config) enabledIndexByDialURL(dialURL string) int {
	return slices.IndexFunc(c.ActiveRelays, func(url string) bool { return matchesDialURL(url, dialURL) })
}

func (c Config) profileIndexByDialURL(dialURL string) int {
	return slices.IndexFunc(c.Profiles, func(p relayprofile.Candidate) bool { return matchesDialURL(p.PublicURL, dialURL) })
}

func (c Config) enabledIndex(address string) int {
	endpoint, err := v2.NormalizeRelayEndpoint(address)
	if err != nil {
		return -1
	}
	return c.enabledIndexByDialURL(endpoint.DialURL)
}

// ProfileNumber identifies a saved mount in relay list order without exposing
// its path or query. Zero means the address is not saved.
func (c Config) ProfileNumber(address string) int {
	index := c.profileIndex(address)
	if index < 0 {
		return 0
	}
	return c.profilePosition(index) + 1
}

func (c Config) profilePosition(index int) int {
	for _, p := range c.pending {
		if p.profile.URL != "" && p.profileIndex <= index {
			index++
		}
	}
	return index
}

func (c Config) SavedAddress(address string) string {
	if i := c.profileIndex(address); i >= 0 {
		return c.Profiles[i].PublicURL
	}
	return address
}

func (c Config) profileIndex(address string) int {
	endpoint, err := v2.NormalizeRelayEndpoint(address)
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
	view.AtCapacity = c.selectedCount() == relayprofile.MaximumEndpoints
	view.Repairs = c.MountRepairs()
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
	if index := c.profileIndex(address); index >= 0 {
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
		if previous.Node.NodeKey != "" && p.Node.NodeKey != previous.Node.NodeKey && previous.AccessKey != "" {
			return Config{}, ErrRelayIdentityChanged
		}
		p.AccessKey, p.Role = previous.AccessKey, previous.Role
	}
	return c.ReplaceIdentity(p)
}

func (c Config) CommunityEnabled() bool { return c.CommunityNodes == nil || *c.CommunityNodes }

func (c Config) ReplaceIdentity(p relayprofile.Candidate) (Config, error) {
	location, err := c.locateProfile(p.PublicURL)
	if err != nil {
		return Config{}, err
	}
	if err := p.Validate(); err != nil {
		return Config{}, err
	}
	// The committed view and the next CLI or desktop read must name the
	// same mount, even when the input required explicit escaping.
	p.PublicURL = relaymount.Explicit(p.PublicURL)
	c.Profiles = slices.Clone(c.Profiles)
	if location.profile < 0 {
		if c.ProfileCount() >= MaximumProfiles {
			return Config{}, ErrProfileLimitReached
		}
		c.Profiles = append(c.Profiles, p)
		// Newly added profiles start enabled whenever a slot is available,
		// independently of whether automatic built-in relays are used.
		if c.selectedCount() < relayprofile.MaximumEndpoints {
			c.ActiveRelays = append(slices.Clone(c.ActiveRelays), p.PublicURL)
		}
	} else {
		// Keep the selected spelling in sync with the profile it names, even
		// when discovery returns an equivalent address in another form.
		if active := location.selection; active >= 0 {
			c.ActiveRelays = slices.Clone(c.ActiveRelays)
			c.ActiveRelays[active] = p.PublicURL
		}
		c.Profiles[location.profile] = p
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

// Profile and selection order are independent. An address can only name a
// resolved profile by its full dial URL, including any routing credential.
type profileLocation struct {
	profile   int
	selection int
}

func (c Config) locateProfile(address string) (profileLocation, error) {
	endpoint, err := validateRelayAddress(address)
	if err != nil {
		return profileLocation{}, err
	}
	return profileLocation{
		profile:   c.profileIndexByDialURL(endpoint.DialURL),
		selection: c.enabledIndexByDialURL(endpoint.DialURL),
	}, nil
}

func (c Config) savedProfile(target string) (profileLocation, error) {
	address, err := c.resolveSavedTarget(target)
	if err != nil {
		return profileLocation{}, err
	}
	location, err := c.locateProfile(address)
	if err != nil {
		return profileLocation{}, err
	}
	if location.profile < 0 {
		return profileLocation{}, preferenceError{message: "relay is not saved"}
	}
	return location, nil
}

func (c *Config) SetEnabled(target string, enabled bool) error {
	location, err := c.savedProfile(target)
	if err != nil {
		return err
	}
	active := location.selection
	switch {
	case enabled && active < 0:
		if c.selectedCount() >= relayprofile.MaximumEndpoints {
			return preferenceError{message: fmt.Sprintf("select at most %d relays", relayprofile.MaximumEndpoints)}
		}
		c.ActiveRelays = append(slices.Clone(c.ActiveRelays), c.Profiles[location.profile].PublicURL)
	case !enabled && active >= 0:
		c.dropEnabled(active)
	}
	return nil
}

type RelayRemoval string

const (
	RemovedProfile   RelayRemoval = "profile"
	RemovedSelection RelayRemoval = "selection"
)

func (c *Config) RemoveRelay(target string) error {
	_, err := c.removeTarget(target)
	return err
}

func (c *Config) removeTarget(target string) (RelayRemoval, error) {
	if strings.HasPrefix(target, repairPrefix) {
		return c.removeRepair(target)
	}
	// Retrying a removal after the resolved profile is gone must never
	// retarget a paused credential that supplied the original spelling.
	if p := c.pausedAddressConflict(target); p != nil {
		slog.Debug("relay_removal_rejected", "reason", "paused_address", "kind", p.repairKind(),
			"profile_index", p.profileIndex, "selection_index", p.selectionIndex, "selected", p.selection != "")
		return "", errRemovalNeedsReference
	}
	location, err := c.savedProfile(target)
	if err != nil {
		return "", err
	}
	if err := c.removeProfile(location); err != nil {
		return "", err
	}
	return RemovedProfile, nil
}

type PreferenceEdit struct {
	Action string `json:"action"`
	Value  string `json:"value"`
}

// Apply updates c for a single interactive preference edit. Invalid URL inputs
// return ErrRelayURL or ErrFrontURL directly; preference state and option
// rejections return ErrInvalidPreference.
func (e PreferenceEdit) Apply(c *Config) error {
	_, err := e.ApplyWithResult(c)
	return err
}

type PreferenceResult struct {
	FrontendSaved bool
	Removal       RelayRemoval
}

// ApplyWithResult identifies the record actually changed under the settings
// lock. Removing a selection leaves its saved relay and credential intact.
func (e PreferenceEdit) ApplyWithResult(c *Config) (PreferenceResult, error) {
	var result PreferenceResult
	switch e.Action {
	case "enable", "disable":
		return result, c.SetEnabled(e.Value, e.Action == "enable")
	case "remove":
		removed, err := c.removeTarget(e.Value)
		return PreferenceResult{Removal: removed}, err
	case "community_nodes":
		switch e.Value {
		case "on", "off":
			enabled := e.Value == "on"
			c.CommunityNodes = &enabled
			return result, nil
		default:
			return result, preferenceError{message: "choose on or off for community nodes"}
		}
	case "mode":
		return result, c.SetMode(e.Value)
	case "confirm-previous":
		return result, c.confirmPrevious(e.Value)
	case "frontend":
		if e.Value != "" {
			if err := ValidateFrontURL(e.Value); err != nil {
				return result, err
			}
		}
		c.FrontURL = e.Value
		result.FrontendSaved = true
		return result, nil
	default:
		return result, preferenceError{message: "unknown sharing preference"}
	}
}
