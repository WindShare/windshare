package relayconfig

import (
	"log/slog"
	"slices"
	"strings"

	"github.com/windshare/windshare/engine/internal/relaymount"
)

type MountRepairKind string

const (
	RepairAddress    MountRepairKind = "address"
	RepairCredential MountRepairKind = "credential"
	RepairSelection  MountRepairKind = "selection"
)

// Reference binds the confirmation to the record the user reviewed, not
// its position in a settings file another process can edit concurrently.
type MountRepair struct {
	Reference string          `json:"reference"`
	Address   string          `json:"address"`
	Previous  string          `json:"previous,omitempty"`
	Selected  bool            `json:"selected"`
	Kind      MountRepairKind `json:"kind"`
}

const (
	repairPrefix     = "mount-"
	savedRelayPrefix = "relay-"
	referenceLength  = 22
)

func (p pendingMount) repairKind() MountRepairKind {
	switch {
	case p.profile.URL == "":
		return RepairSelection
	case p.profile.AccessKey != "" || strings.Contains(p.profile.URL, "?"):
		return RepairCredential
	default:
		return RepairAddress
	}
}

func (p pendingMount) address() string {
	if p.profile.URL != "" {
		return p.profile.URL
	}
	return p.selection
}

func (p pendingMount) reference(c Config) string {
	var binding string
	if p.profile.URL == "" {
		binding = c.RelayRevision(p.selectionTarget.previousBase)
	}
	digest := revisionDigest(struct {
		Profile   savedRelay
		Selection string
		Binding   string
	}{p.profile, p.selection, binding})
	return repairPrefix + digest[:referenceLength]
}

func (p pendingMount) previous(c Config) string {
	if p.profile.URL == "" {
		dial := p.selectionTarget.previousDial
		if dial == "" || c.profileIndexByDialURL(dial) < 0 || c.enabledIndexByDialURL(dial) >= 0 {
			return ""
		}
		return p.selectionTarget.previousBase
	}
	if p.profileTarget.previousDial == "" || c.profileIndexByDialURL(p.profileTarget.previousDial) >= 0 {
		return ""
	}
	if p.selection != "" && !p.profileTarget.samePrevious(p.selectionTarget) {
		return ""
	}
	return p.profileTarget.previousBase
}

func (c Config) MountRepairs() []MountRepair {
	if len(c.pending) == 0 {
		return nil
	}
	repairs := make([]MountRepair, 0, len(c.pending))
	for _, p := range c.pending {
		repairs = append(repairs, MountRepair{Reference: p.reference(c),
			Address: DisplayRelayAddress(p.address()), Previous: DisplayRelayAddress(p.previous(c)),
			Selected: p.selection != "", Kind: p.repairKind()})
	}
	return repairs
}

func (c Config) repairByReference(ref string) (pendingMount, error) {
	for _, p := range c.pending {
		if ref == p.reference(c) {
			return p, nil
		}
	}
	return pendingMount{}, errRelayChanged
}

func (c *Config) confirmPrevious(ref string) error {
	p, err := c.repairByReference(ref)
	if err != nil {
		return err
	}
	previous := p.previous(*c)
	if previous == "" {
		return preferenceError{message: "the previous address cannot be confirmed. Review the saved relays again"}
	}
	disk := c.document()
	if p.profile.URL != "" {
		disk.Profiles[p.profileIndex].URL = previous
	}
	if p.selection != "" {
		disk.ActiveRelays[p.selectionIndex] = previous
	}
	return c.applyRepair(disk, "confirm_previous", p)
}

func (c *Config) applyRepair(disk document, action string, p pendingMount) error {
	next, err := configFromDocument(disk)
	if err != nil {
		return err
	}
	slog.Debug("relay_mount_repair_staged", "action", action, "profile_index", p.profileIndex, "selected", p.selection != "", "remaining", len(next.pending))
	*c = next
	return nil
}

func (c Config) pausedAddressConflict(address string) *pendingMount {
	if len(c.pending) == 0 || !relaymount.Inspect(address).Ambiguous() {
		return nil
	}
	ep, err := validateRelayAddress(address)
	if err != nil {
		return nil
	}
	for i := range c.pending {
		p := &c.pending[i]
		if p.profileTarget.currentDial == ep.DialURL || p.selectionTarget.currentDial == ep.DialURL {
			return p
		}
	}
	return nil
}

func (c *Config) removeRepair(ref string) (RelayRemoval, error) {
	p, err := c.repairByReference(ref)
	if err != nil {
		return "", err
	}
	disk := c.document()
	removed := RemovedSelection
	if p.profile.URL != "" {
		disk.Profiles = slices.Delete(disk.Profiles, p.profileIndex, p.profileIndex+1)
		removed = RemovedProfile
	}
	if p.selection != "" {
		disk.ActiveRelays = slices.Delete(disk.ActiveRelays, p.selectionIndex, p.selectionIndex+1)
	}
	if err := c.applyRepair(disk, "remove", p); err != nil {
		return "", err
	}
	return removed, nil
}

func (c *Config) removeProfile(location profileLocation) error {
	disk := c.document()
	i := c.profilePosition(location.profile)
	disk.Profiles = slices.Delete(disk.Profiles, i, i+1)

	drop := make([]bool, len(disk.ActiveRelays))
	if location.selection >= 0 {
		drop[c.selectionPosition(location.selection)] = true
	}
	// A paused selection without its own profile can still refer to another
	// saved mount. Keep its slot until the last possible target disappears.
	for _, p := range c.pending {
		if p.profile.URL != "" {
			continue
		}
		drop[p.selectionIndex] = !c.hasOtherProfile(p.selectionTarget.previousDial, location.profile) &&
			!c.hasOtherProfile(p.selectionTarget.currentDial, location.profile)
	}
	for i := len(disk.ActiveRelays) - 1; i >= 0; i-- {
		if drop[i] {
			disk.ActiveRelays = slices.Delete(disk.ActiveRelays, i, i+1)
		}
	}
	next, err := configFromDocument(disk)
	if err != nil {
		return err
	}
	*c = next
	return nil
}

func (c Config) hasOtherProfile(dial string, removed int) bool {
	i := c.profileIndexByDialURL(dial)
	return i >= 0 && i != removed
}

func (c Config) pendingProfile(dial string) *pendingMount {
	for i := range c.pending {
		if c.pending[i].matchesProfile(dial) {
			return &c.pending[i]
		}
	}
	return nil
}
