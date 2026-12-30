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
		binding = c.RelayRevision(p.targets.Previous)
	}
	digest := revisionDigest(struct {
		Profile   savedRelay
		Selection string
		Binding   string
	}{p.profile, p.selection, binding})
	return repairPrefix + digest[:referenceLength]
}

func (p pendingMount) previous(c Config) string {
	previous := p.targets.Previous
	ep, err := validateRelayAddress(previous)
	if err != nil {
		return ""
	}
	if p.profile.URL == "" {
		if c.profileIndexByDialURL(ep.DialURL) < 0 || c.enabledIndexByDialURL(ep.DialURL) >= 0 {
			return ""
		}
		return previous
	}
	if c.profileIndexByDialURL(ep.DialURL) >= 0 {
		return ""
	}
	if p.selection != "" && !matchesDialURL(relaymount.Inspect(p.selection).Previous, ep.DialURL) {
		return ""
	}
	return previous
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

func (c *Config) confirmPrevious(ref string) error {
	for _, p := range c.pending {
		if ref != p.reference(*c) {
			continue
		}
		previous := p.previous(*c)
		if previous == "" {
			break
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
	return preferenceError{message: "relay has changed or the previous address cannot be confirmed. Review the saved relays again"}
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

func (c *Config) removeWithPending(address string) (RelayRemoval, error) {
	disk := c.document()
	for _, p := range c.pending {
		if address != p.reference(*c) && address != p.address() {
			continue
		}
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
	if strings.HasPrefix(address, repairPrefix) {
		return "", preferenceError{message: "relay has changed. Review the saved relays again"}
	}
	_, dial, err := c.savedProfileIndex(address)
	if err != nil {
		return "", err
	}
	i := c.ProfileNumber(address) - 1
	disk.Profiles = slices.Delete(disk.Profiles, i, i+1)
	disk.ActiveRelays = slices.DeleteFunc(disk.ActiveRelays, func(raw string) bool {
		forms := relaymount.Inspect(raw)
		if !forms.Ambiguous() {
			return matchesDialURL(raw, dial)
		}
		for _, p := range c.pending {
			if p.selection == raw && p.profile.URL == "" {
				return matchesDialURL(forms.Previous, dial) || matchesDialURL(forms.Current, dial)
			}
		}
		return false
	})
	next, err := configFromDocument(disk)
	if err != nil {
		return "", err
	}
	*c = next
	return RemovedProfile, nil
}

func (c Config) pendingProfile(dial string) *pendingMount {
	for i := range c.pending {
		if c.pending[i].matchesProfile(dial) {
			return &c.pending[i]
		}
	}
	return nil
}
