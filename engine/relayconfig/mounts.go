package relayconfig

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/windshare/windshare/core/networkendpoint"
	"github.com/windshare/windshare/engine/internal/relaymount"
	"github.com/windshare/windshare/engine/relayprofile"
)

// A selection can itself be ambiguous even when the profile is explicit.
// Keep that reference separate so a known profile still works with --relay.
type pendingMount struct {
	targets        relaymount.Targets
	profile        savedRelay
	profileIndex   int
	selection      string
	selectionIndex int
}

func (p pendingMount) matchesProfile(dial string) bool {
	if p.profile.URL == "" {
		return false
	}
	return matchesDialURL(p.targets.Current, dial) || matchesDialURL(p.targets.Previous, dial)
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
		c.pending = append(c.pending, pendingMount{targets: targets, profile: p, profileIndex: i})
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

func (c *Config) holdSelection(index int, raw string, forms relaymount.Targets) error {
	ep, err := validateRelayAddress(raw)
	if err != nil {
		return invalidRelayFieldError(fmt.Sprintf("active_relays[%d]", index), err)
	}
	// Match the complete dial address, including routing queries. Never
	// infer authorization from either possible spelling of an unresolved URL.
	match := -1
	for i, p := range c.pending {
		if p.selection != "" && matchesDialURL(p.selection, ep.DialURL) {
			return activeRelayError(index)
		}
		if p.matchesProfile(ep.DialURL) {
			if match >= 0 {
				return activeRelayError(index)
			}
			match = i
		}
	}
	if match >= 0 {
		p := &c.pending[match]
		if p.selection != "" {
			return activeRelayError(index)
		}
		if !forms.Ambiguous() && p.addressOnly() {
			// The selection already names one exact target. Restore the
			// profile at its original position, excluding earlier held rows.
			c.Profiles = slices.Insert(c.Profiles, p.profileIndex-match, relayprofile.Candidate{PublicURL: raw})
			c.ActiveRelays = append(c.ActiveRelays, raw)
			c.pending = slices.Delete(c.pending, match, match+1)
			return nil
		}
		p.selection, p.selectionIndex = raw, index
		return nil
	}
	if !forms.Ambiguous() || (c.profileIndex(forms.Current) < 0 && c.profileIndex(forms.Previous) < 0) {
		return activeRelayError(index)
	}
	c.pending = append(c.pending, pendingMount{targets: forms, selection: raw, selectionIndex: index})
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
	for _, p := range c.pending {
		if p.selection == "" {
			continue
		}
		forms := relaymount.Inspect(p.selection)
		ep, _ := networkendpoint.NormalizeRelay(forms.Current)
		if !forms.Ambiguous() && saved[ep.DialURL] {
			return ambiguousMountError(fmt.Sprintf("active_relays[%d]", p.selectionIndex))
		}
		if p.profile.URL == "" && !saved[ep.DialURL] && c.profileIndex(forms.Previous) < 0 {
			return activeRelayError(p.selectionIndex)
		}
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
