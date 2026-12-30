package relayconfig

import (
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/windshare/windshare/engine/internal/relaymount"
	"github.com/windshare/windshare/engine/relayprofile"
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

func (t mountTable) resolveTarget(ref string) (mountEndpoint, error) {
	if !strings.HasPrefix(ref, savedRelayPrefix) {
		return parseEndpoint(ref)
	}
	for _, m := range t.profiles {
		if !m.paused() && SavedRelayTarget(m.current.base) == ref {
			return m.current, nil
		}
	}
	return mountEndpoint{}, errRelayChanged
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

// ProfileNumber reports the original position, including paused rows before it.
func (c Config) ProfileNumber(address string) int { return c.profileIndex(address) + 1 }

func (c Config) SavedAddress(address string) string {
	if i := c.profileIndex(address); i >= 0 {
		return c.Profiles[i].PublicURL
	}
	return address
}

func (c Config) profileIndex(address string) int {
	target, err := parseEndpoint(address)
	if err != nil {
		return -1
	}
	table, err := c.profileMounts()
	if err != nil {
		return -1
	}
	return table.readyProfile(target.dial)
}

func (c Config) Preferences(defaultFrontend string) Preferences {
	view := Preferences{CommunityNodes: c.CommunityEnabled(), Mode: Automatic, Frontend: c.FrontURL, CustomFrontend: c.FrontURL != "", Relays: []RelayView{}}
	if c.ConfiguredOnly {
		view.Mode = Selected
	}
	if view.Frontend == "" {
		view.Frontend = defaultFrontend
	}
	view.AtCapacity = len(c.SelectionOrder) == relayprofile.MaximumEndpoints
	v, err := c.mounts()
	if err != nil {
		return view
	}
	view.Repairs = c.mountRepairs(v)
	view.Relays = v.relayViews(c)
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

func (t mountTable) checkNewProfile(dial string) error {
	// An explicit choice attached to a paused profile must not become
	// authority for a newly added credential when settings are reloaded.
	for i, m := range t.selections {
		if !m.paused() && m.current.dial == dial {
			return ambiguousMountError(fmt.Sprintf("active_relays[%d]", i))
		}
	}
	if len(t.profiles) >= MaximumProfiles {
		return ErrProfileLimitReached
	}
	return nil
}

func (c Config) ReplaceIdentity(p relayprofile.Candidate) (Config, error) {
	v, err := c.mounts()
	if err != nil {
		return Config{}, err
	}
	target, err := parseEndpoint(p.PublicURL)
	if err != nil {
		return Config{}, err
	}
	index := v.readyProfile(target.dial)
	if err := p.Validate(); err != nil {
		return Config{}, err
	}
	// The committed view and the next CLI or desktop read must name the
	// same mount, even when the input required explicit escaping.
	p.PublicURL = relaymount.Explicit(p.PublicURL)
	c.Profiles = slices.Clone(c.Profiles)
	if index < 0 {
		if err := v.checkNewProfile(target.dial); err != nil {
			return Config{}, err
		}
		c.Profiles = append(c.Profiles, p)
		// Newly added profiles start enabled whenever a slot is available,
		// independently of whether automatic built-in relays are used.
		if len(c.SelectionOrder) < relayprofile.MaximumEndpoints {
			c.SelectionOrder = append(slices.Clone(c.SelectionOrder), p.PublicURL)
		}
	} else {
		// Keep the selected spelling in sync with the profile it names, even
		// when discovery returns an equivalent address in another form.
		if active := v.selectionFor(index); active >= 0 {
			c.SelectionOrder = slices.Clone(c.SelectionOrder)
			c.SelectionOrder[active] = p.PublicURL
		}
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

func (v mountView) savedTarget(ep mountEndpoint) (mountLocation, error) {
	index := v.readyProfile(ep.dial)
	if index < 0 {
		return mountLocation{}, preferenceError{message: "relay is not saved"}
	}
	return mountLocation{index, v.selectionFor(index)}, nil
}

func (c *Config) SetEnabled(target string, enabled bool) error {
	v, err := c.mounts()
	if err != nil {
		return err
	}
	// A repair reference identifies a saved choice, but cannot authorize
	// either interpretation of its address.
	if strings.HasPrefix(target, repairPrefix) {
		row, err := c.repairByReference(v, target)
		if err != nil {
			return err
		}
		if enabled {
			return preferenceError{message: "review the saved address before enabling this relay"}
		}
		c.deselect(row)
		return nil
	}
	ep, err := v.resolveTarget(target)
	if err != nil {
		return err
	}
	row, err := v.savedTarget(ep)
	if err != nil {
		return err
	}
	switch {
	case enabled && row.selection < 0:
		if len(c.SelectionOrder) >= relayprofile.MaximumEndpoints {
			return preferenceError{message: fmt.Sprintf("select at most %d relays", relayprofile.MaximumEndpoints)}
		}
		c.SelectionOrder = append(slices.Clone(c.SelectionOrder), c.Profiles[row.profile].PublicURL)
	case !enabled:
		c.deselect(row)
	}
	return nil
}

func (c *Config) deselect(row mountLocation) {
	if row.selection < 0 {
		return
	}
	c.SelectionOrder = slices.Delete(slices.Clone(c.SelectionOrder), row.selection, row.selection+1)
	slog.Debug("relay_deselection_staged", "profile_index", row.profile, "selection_index", row.selection)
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
	v, err := c.mounts()
	if err != nil {
		return "", err
	}
	if strings.HasPrefix(target, repairPrefix) {
		row, err := c.repairByReference(v, target)
		if err != nil {
			return "", err
		}
		return c.removeRecord(v, row)
	}
	ep, err := v.resolveTarget(target)
	if err != nil {
		return "", err
	}
	// An ambiguous spelling must never delete a different record on retry.
	if relaymount.Inspect(target).Ambiguous() {
		for _, p := range v.repairs() {
			profileMatch := p.profile >= 0 && v.profiles[p.profile].current.dial == ep.dial
			selectionMatch := p.selection >= 0 && v.selections[p.selection].current.dial == ep.dial
			if profileMatch || selectionMatch {
				slog.Debug("relay_removal_rejected", "reason", "paused_address", "profile_index", p.profile, "selection_index", p.selection)
				return "", errRemovalNeedsReference
			}
		}
	}
	row, err := v.savedTarget(ep)
	if err != nil {
		return "", err
	}
	return c.removeRecord(v, row)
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
