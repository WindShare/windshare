package relayconfig

import (
	"cmp"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/windshare/windshare/engine/internal/relaymount"
	"github.com/windshare/windshare/engine/relayprofile"
)

// A stored spelling can name two different dial targets. Compare full dial
// URLs (including routing queries), never the query-free protocol identity.
type mountTarget struct {
	currentDial  string
	previousDial string
	previousBase string
}

func storedTarget(forms relaymount.Targets, currentDial string) mountTarget {
	if !forms.Ambiguous() {
		return mountTarget{currentDial: currentDial, previousDial: currentDial, previousBase: forms.Previous}
	}
	// A previously decoded separator can expose an invalid path segment.
	// Such a target cannot establish a historical match or be confirmed.
	previous, err := validateRelayAddress(forms.Previous)
	if err != nil {
		return mountTarget{currentDial: currentDial}
	}
	return mountTarget{currentDial: currentDial, previousDial: previous.DialURL, previousBase: forms.Previous}
}

func (t mountTarget) samePrevious(other mountTarget) bool {
	return t.previousDial != "" && t.previousDial == other.previousDial
}

func (t mountTarget) explicit() bool { return t.currentDial == t.previousDial }

// A selection can itself be ambiguous even when the profile is explicit.
// Keep that reference separate so a known profile still works with --relay.
type pendingMount struct {
	profile         savedRelay
	profileIndex    int
	profileTarget   mountTarget
	selection       string
	selectionIndex  int
	selectionTarget mountTarget
}

func (p pendingMount) matchesProfile(dial string) bool {
	return dial != "" && (p.profileTarget.currentDial == dial || p.profileTarget.previousDial == dial)
}

// Only a bare guest address has no authority or discovery data to move.
// Even without an access key, a query can itself be a routing credential.
func (p pendingMount) addressOnly() bool {
	return p.profile.URL != "" && !strings.Contains(p.profile.URL, "?") &&
		p.profile == (savedRelay{URL: p.profile.URL})
}

func (p savedRelay) candidate() relayprofile.Candidate {
	return relayprofile.Candidate{
		Role: p.Role, Node: p.Node, ManagedTurn: p.ManagedTurn,
		PublicURL: p.URL, AccessKey: p.AccessKey,
		ConsoleURL: p.ConsoleURL, OfferedFrontend: p.OfferedFrontend,
	}
}

func (c *Config) resolveMounts(disk document) error {
	if disk.Profiles == nil || len(disk.Profiles) > MaximumProfiles {
		return ErrConfig
	}
	if len(disk.ActiveRelays) > relayprofile.MaximumEndpoints {
		return tooManyActiveRelaysError()
	}
	c.Profiles = make([]relayprofile.Candidate, 0, len(disk.Profiles))
	held := map[string]int{}
	for i, p := range disk.Profiles {
		targets := relaymount.Inspect(p.URL)
		if !targets.Ambiguous() {
			c.Profiles = append(c.Profiles, p.candidate())
			continue
		}
		// Only uncertainty about the mount is recoverable. A malformed
		// credential, invalid address or duplicate is still a document error.
		ep, err := validateRelayAddress(p.URL)
		if err != nil {
			return invalidRelayFieldError(fmt.Sprintf("profiles[%d].url", i), err)
		}
		if err := validateRelayMetadata(i, p.candidate()); err != nil {
			return err
		}
		if p.candidate().Validate() != nil {
			return ErrConfig
		}
		if first, duplicate := held[ep.IdentityURL]; duplicate {
			return duplicateProfileError(first, i)
		}
		held[ep.IdentityURL] = i
		c.pending = append(c.pending, pendingMount{profile: p, profileIndex: i, profileTarget: storedTarget(targets, ep.DialURL)})
	}
	for i, raw := range disk.ActiveRelays {
		forms := relaymount.Inspect(raw)
		if !forms.Ambiguous() && (len(c.pending) == 0 || c.profileIndex(raw) >= 0) {
			c.ActiveRelays = append(c.ActiveRelays, raw)
			continue
		}
		if err := c.holdSelection(i, raw, forms); err != nil {
			return err
		}
	}
	return nil
}

// A direct match takes precedence. Older writers could change just the
// profile spelling, so a unique previous dial target also links two paused
// rows. This relationship never supplies a credential or activates a guest.
func (c Config) suspendedProfileIndex(index int, target mountTarget) (int, error) {
	match := -1
	for i := range c.pending {
		p := &c.pending[i]
		if p.selectionTarget.currentDial == target.currentDial {
			return -1, activeRelayError(index)
		}
		if p.matchesProfile(target.currentDial) {
			if match >= 0 {
				return -1, activeRelayError(index)
			}
			match = i
		}
	}
	if match >= 0 || target.explicit() || target.previousDial == "" {
		return match, nil
	}
	for i := range c.pending {
		if !c.pending[i].profileTarget.samePrevious(target) {
			continue
		}
		if match >= 0 {
			return -1, activeRelayError(index)
		}
		match = i
	}
	if match >= 0 {
		slog.Debug("relay_selection_matched_previous_target", "profile_index", c.pending[match].profileIndex, "selection_index", index)
	}
	return match, nil
}

func (c *Config) holdSelection(index int, raw string, forms relaymount.Targets) error {
	ep, err := validateRelayAddress(raw)
	if err != nil {
		return invalidRelayFieldError(fmt.Sprintf("active_relays[%d]", index), err)
	}
	target := storedTarget(forms, ep.DialURL)
	match, err := c.suspendedProfileIndex(index, target)
	if err != nil {
		return err
	}
	if match < 0 {
		if target.explicit() {
			return activeRelayError(index)
		}
		// Validate selection-only references together against the final
		// profile set, after explicit guest choices have been resolved.
		c.pending = append(c.pending, pendingMount{selection: raw, selectionIndex: index, selectionTarget: target})
		return nil
	}
	p := &c.pending[match]
	if p.selection != "" {
		return activeRelayError(index)
	}
	if target.explicit() && p.addressOnly() {
		// The selection already names one exact target. Restore the
		// profile at its original position, excluding earlier held rows.
		c.Profiles = slices.Insert(c.Profiles, p.profileIndex-match, relayprofile.Candidate{PublicURL: raw})
		c.ActiveRelays = append(c.ActiveRelays, raw)
		c.pending = slices.Delete(c.pending, match, match+1)
		return nil
	}
	p.selection, p.selectionIndex, p.selectionTarget = raw, index, target
	return nil
}

func (c Config) ProfileCount() int {
	n := len(c.Profiles)
	for _, p := range c.pending {
		if p.profile.URL != "" {
			n++
		}
	}
	return n
}

func (c Config) ReservedSlots() int {
	n := 0
	for _, p := range c.pending {
		if p.selection != "" {
			n++
		}
	}
	return n
}

func (c Config) selectedCount() int { return len(c.ActiveRelays) + c.ReservedSlots() }

// Never let an added profile silently capture an explicit selection that
// was attached to a suspended record when the settings were read.
func (c Config) validatePendingReferences(saved map[string]bool) error {
	if len(c.pending) == 0 {
		return nil
	}
	selected := map[string]bool{}
	for _, p := range c.pending {
		if p.selection == "" {
			continue
		}
		target := p.selectionTarget
		if target.explicit() && saved[target.currentDial] {
			return ambiguousMountError(fmt.Sprintf("active_relays[%d]", p.selectionIndex))
		}
		if p.profile.URL != "" {
			continue
		}
		// Several historical spellings of the same saved profile still
		// represent one selection, even if their current dial URLs differ.
		dial := target.currentDial
		if !saved[dial] {
			dial = target.previousDial
		}
		if !saved[dial] || selected[dial] {
			return activeRelayError(p.selectionIndex)
		}
		selected[dial] = true
	}
	return nil
}

func (c Config) selectionPosition(index int) int {
	if len(c.pending) == 0 {
		return index
	}
	var reserved [relayprofile.MaximumEndpoints]bool
	for _, p := range c.pending {
		if p.selection != "" {
			reserved[p.selectionIndex] = true
		}
	}
	for i, held := range reserved {
		if i > index {
			break
		}
		if held {
			index++
		}
	}
	return index
}

// Interleave suspended records at their original positions. Activation order
// is independent of profile order and affects relay planning after repair.
func (c Config) restorePending(disk *document) {
	if len(c.pending) == 0 {
		return
	}
	disk.Profiles = slices.Grow(disk.Profiles, len(c.pending))
	for _, p := range c.pending {
		if p.profile.URL != "" {
			disk.Profiles = slices.Insert(disk.Profiles, min(p.profileIndex, len(disk.Profiles)), p.profile)
		}
	}
	ordered := slices.Clone(c.pending)
	slices.SortFunc(ordered, func(a, b pendingMount) int { return cmp.Compare(a.selectionIndex, b.selectionIndex) })
	for _, p := range ordered {
		if p.selection != "" {
			disk.ActiveRelays = slices.Insert(disk.ActiveRelays, min(p.selectionIndex, len(disk.ActiveRelays)), p.selection)
		}
	}
}

func (c *Config) dropEnabled(index int) {
	if len(c.pending) > 0 {
		pos := c.selectionPosition(index)
		c.pending = slices.Clone(c.pending)
		for i, p := range c.pending {
			if p.selectionIndex > pos {
				c.pending[i].selectionIndex--
			}
		}
	}
	c.ActiveRelays = slices.Delete(slices.Clone(c.ActiveRelays), index, index+1)
}
