package relayconfig

import (
	"errors"
	"log/slog"
	"slices"
	"strings"

	"github.com/windshare/windshare/core/networkendpoint"
)

type MountRepairKind string

const (
	RepairAddress    MountRepairKind = "address"
	RepairCredential MountRepairKind = "credential"
	RepairSelection  MountRepairKind = "selection"
)

type MountConfirmation string

const (
	ConfirmationAvailable        MountConfirmation = "available"
	ConfirmationIdentityConflict MountConfirmation = "identity_conflict"
	ConfirmationUnavailable      MountConfirmation = "unavailable"
)

// Reference binds the confirmation to the record the user reviewed, not
// its position in a settings file another process can edit concurrently.
type MountRepair struct {
	Reference    string            `json:"reference"`
	Address      string            `json:"address"`
	Confirmation MountConfirmation `json:"confirmation"`
	Previous     string            `json:"previous,omitempty"`
	Selected     bool              `json:"selected"`
	Kind         MountRepairKind   `json:"kind"`
}

const (
	repairPrefix      = "mount-"
	savedRelayPrefix  = "relay-"
	referenceLength   = 22
	hiddenQuerySuffix = "?…"
)

// A redacted route must not look like a complete, queryless address
// when the user decides whether to keep the original authorization.
func repairAddressLabel(address string) string {
	base := networkendpoint.DisplayRelayAddress(address)
	if base != address {
		return base + hiddenQuerySuffix
	}
	return base
}

// An edit refers to one saved row, one selection, or both. These positions
// are local to a projection. A missing row is represented by -1. Only the
// content-bound reference leaves the projection.
type mountLocation struct {
	profile, selection int
}

func (v mountView) repairs() []mountLocation {
	var repairs []mountLocation
	for i, m := range v.profiles {
		if m.paused() {
			repairs = append(repairs, mountLocation{i, v.selectionFor(i)})
		}
	}
	for i, b := range v.bindings[:len(v.selections)] {
		if b.profile < 0 {
			repairs = append(repairs, mountLocation{-1, i})
		}
	}
	return repairs
}

func (p mountLocation) describe(c Config, v mountView) MountRepair {
	var profile savedRelay
	var selection, binding string
	if p.selection >= 0 {
		selection = c.SelectionOrder[p.selection]
	}
	kind := RepairSelection
	address := selection
	if p.profile >= 0 {
		profile = savedProfile(c.Profiles[p.profile])
		address = profile.URL
		kind = RepairAddress
		if profile.AccessKey != "" || strings.Contains(profile.URL, "?") {
			kind = RepairCredential
		}
	} else {
		binding = c.relayRevision(v.mountTable, v.selections[p.selection].previous.dial)
	}
	digest := revisionDigest(struct {
		Profile   savedRelay
		Selection string
		Binding   string
	}{profile, selection, binding})
	return MountRepair{
		Reference: repairPrefix + digest[:referenceLength],
		Address:   repairAddressLabel(address),
		Selected:  p.selection >= 0,
		Kind:      kind,
	}
}

func (p mountLocation) previous(v mountView) mountEndpoint {
	if p.profile < 0 {
		// Restoring a selection needs the original dial target, including
		// its routing query. A shared protocol identity is insufficient.
		prev := v.selections[p.selection].previous
		if v.readyProfile(prev.dial) < 0 {
			return mountEndpoint{}
		}
		return prev
	}
	prev := v.profiles[p.profile].previous
	if p.selection >= 0 && prev.dial != v.selections[p.selection].previous.dial {
		return mountEndpoint{}
	}
	return prev
}

// Only nonempty URL strings change. Their encoded byte deltas include JSON
// escapes and do not depend on the rest of the saved document.
func settingSizeChange(before, after string) int {
	old, _ := encodeSetting(before)
	next, _ := encodeSetting(after)
	return len(next) - len(old)
}

// The table is scratch space private to this read. Substitute only the
// affected parsed targets and reuse the save-time constraints. No proposal
// mutates a saved record or affects the next proposal.
func (p mountLocation) plan(v mountView, size int) (string, error) {
	previous := p.previous(v)
	if previous.dial == "" {
		return "", preferenceError{message: "the previous address cannot be confirmed. Review the saved relays again"}
	}
	target := explicitMount(previous)
	if i := p.profile; i >= 0 {
		if err := v.ready.check(i, previous); err != nil {
			return "", err
		}
		old := v.profiles[i]
		size += settingSizeChange(old.current.base, previous.base)
		v.profiles[i] = target
		defer func() { v.profiles[i] = old }()
	}
	if i := p.selection; i >= 0 {
		old := v.selections[i]
		size += settingSizeChange(old.current.base, previous.base)
		v.selections[i] = target
		defer func() { v.selections[i] = old }()
	}
	if _, err := v.bind(); err != nil {
		return "", err
	}
	if err := checkConfigSize(size); err != nil {
		return "", err
	}
	return previous.base, nil
}

func (c Config) MountRepairs() []MountRepair {
	v, err := c.mounts()
	if err != nil {
		return nil
	}
	return c.mountRepairs(v)
}

func (c Config) mountRepairs(v mountView) []MountRepair {
	targets := v.repairs()
	if len(targets) == 0 {
		return nil
	}
	data, baseErr := c.encodeFields()
	repairs := make([]MountRepair, 0, len(targets))
	for _, p := range targets {
		repair := p.describe(c, v)
		previous, err := p.plan(v, len(data))
		switch {
		case err == nil && baseErr == nil:
			repair.Confirmation = ConfirmationAvailable
			repair.Previous = repairAddressLabel(previous)
		case errors.Is(err, ErrDuplicateRelayIdentity):
			repair.Confirmation = ConfirmationIdentityConflict
		default:
			repair.Confirmation = ConfirmationUnavailable
		}
		repairs = append(repairs, repair)
	}
	return repairs
}

func (c Config) repairByReference(v mountView, ref string) (mountLocation, error) {
	for _, p := range v.repairs() {
		if ref == p.describe(c, v).Reference {
			return p, nil
		}
	}
	return mountLocation{}, errRelayChanged
}

func (c *Config) confirmPrevious(ref string) error {
	v, err := c.mounts()
	if err != nil {
		return err
	}
	p, err := c.repairByReference(v, ref)
	if err != nil {
		return err
	}
	data, err := c.encodeFields()
	if err != nil {
		return err
	}
	previous, err := p.plan(v, len(data))
	if err != nil {
		return err
	}
	if p.profile >= 0 {
		c.Profiles = slices.Clone(c.Profiles)
		c.Profiles[p.profile].PublicURL = previous
	}
	if p.selection >= 0 {
		c.SelectionOrder = slices.Clone(c.SelectionOrder)
		c.SelectionOrder[p.selection] = previous
	}
	slog.Debug("relay_mount_repair_staged", "action", "confirm_previous", "profile_index", p.profile, "selection_index", p.selection)
	return nil
}

func (c *Config) removeRecord(v mountView, target mountLocation) (RelayRemoval, error) {
	next := *c
	removed := RemovedSelection
	if target.profile >= 0 {
		next.Profiles = slices.Delete(slices.Clone(c.Profiles), target.profile, target.profile+1)
		removed = RemovedProfile
	}
	next.SelectionOrder = slices.Clone(c.SelectionOrder)
	for i := len(v.selections) - 1; i >= 0; i-- {
		drop := i == target.selection
		if !drop && target.profile >= 0 && v.bindings[i].profile < 0 {
			// An ambiguous selection stays reserved until its last possible
			// saved target disappears.
			choice := v.selections[i]
			other := func(dial string) bool {
				j := v.readyProfile(dial)
				return j >= 0 && j != target.profile
			}
			drop = !other(choice.current.dial) && !other(choice.previous.dial)
		}
		if drop {
			next.SelectionOrder = slices.Delete(next.SelectionOrder, i, i+1)
		}
	}
	if err := next.Validate(); err != nil {
		return "", err
	}
	*c = next
	slog.Debug("relay_mount_repair_staged", "action", "remove", "profile_index", target.profile, "selection_index", target.selection)
	return removed, nil
}
