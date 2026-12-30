package relayconfig

import (
	"fmt"
	"slices"
	"strings"

	"github.com/windshare/windshare/engine/internal/relaymount"
	"github.com/windshare/windshare/engine/relayprofile"
)

// Identity excludes the routing query. Only a full dial match may bind a
// credential; the protocol identity is used solely for uniqueness.
type mountEndpoint struct {
	base, dial, identity string
}

type mountTarget struct {
	current, previous mountEndpoint
}

func parseEndpoint(base string) (mountEndpoint, error) {
	ep, err := validateRelayAddress(base)
	if err != nil {
		return mountEndpoint{}, err
	}
	return mountEndpoint{base: base, dial: ep.DialURL, identity: ep.IdentityURL}, nil
}

func parseMount(raw string) (mountTarget, error) {
	current, err := parseEndpoint(raw)
	if err != nil {
		return mountTarget{}, err
	}
	target := explicitMount(current)
	if forms := relaymount.Inspect(raw); forms.Ambiguous() {
		// A decoded separator can expose an invalid path segment. Such a
		// target must never match an old selection or be offered for repair.
		target.previous, _ = parseEndpoint(forms.Previous)
	}
	return target, nil
}

func explicitMount(ep mountEndpoint) mountTarget { return mountTarget{current: ep, previous: ep} }
func (m mountTarget) paused() bool               { return m.current.dial != m.previous.dial }
func (m mountTarget) matches(dial string) bool {
	return dial != "" && (m.current.dial == dial || m.previous.dial == dial)
}

// Guest selection can disambiguate a bare address. A query may itself
// carry authority, even without a separate access key.
func addressOnly(p relayprofile.Candidate) bool {
	return !strings.Contains(p.PublicURL, "?") && p == (relayprofile.Candidate{PublicURL: p.PublicURL})
}

// A projection belongs to one read or edit. Its indexes are positions in the
// original sequences and never survive a mutation of Config.
type mountTable struct {
	profiles   []mountTarget
	selections []mountTarget
}

func (c Config) profileMounts() (mountTable, error) {
	if len(c.Profiles) > MaximumProfiles {
		return mountTable{}, ErrConfig
	}
	t := mountTable{profiles: make([]mountTarget, len(c.Profiles))}
	for i, p := range c.Profiles {
		m, err := parseMount(p.PublicURL)
		if err != nil {
			return mountTable{}, invalidRelayFieldError(fmt.Sprintf("profiles[%d].url", i), err)
		}
		t.profiles[i] = m
	}
	return t, nil
}

func (c Config) parseMounts() (mountTable, error) {
	if len(c.SelectionOrder) > relayprofile.MaximumEndpoints {
		return mountTable{}, tooManyActiveRelaysError()
	}
	t, err := c.profileMounts()
	if err != nil {
		return mountTable{}, err
	}
	t.selections = make([]mountTarget, len(c.SelectionOrder))
	for i, raw := range c.SelectionOrder {
		m, err := parseMount(raw)
		if err != nil {
			return mountTable{}, invalidRelayFieldError(fmt.Sprintf("active_relays[%d]", i), err)
		}
		t.selections[i] = m
	}
	return t, nil
}

func (t mountTable) readyProfile(dial string) int {
	return slices.IndexFunc(t.profiles, func(m mountTarget) bool { return !m.paused() && m.current.dial == dial })
}

func (t mountTable) pendingProfiles(dial string) []int {
	var matches []int
	for i, m := range t.profiles {
		if m.paused() && m.matches(dial) {
			matches = append(matches, i)
		}
	}
	return matches
}

// Even a disabled ready profile owns its protocol identity. Paused records
// only enter this index when their original authorization is confirmed.
type readyIdentities map[string]int

func (ids readyIdentities) check(index int, target mountEndpoint) error {
	if other, ok := ids[target.identity]; ok {
		return duplicateProfileError(min(index, other), max(index, other))
	}
	return nil
}

func (t mountTable) indexProfiles() (readyIdentities, error) {
	// Either path interpretation alone can collapse distinct saved rows.
	// A routing query alone has never distinguished two relay identities.
	type history struct{ current, previous string }
	paused := make(map[history]int)
	ready := make(readyIdentities, len(t.profiles))
	for i, m := range t.profiles {
		if m.paused() {
			key := history{m.current.identity, m.previous.identity}
			if first, ok := paused[key]; ok {
				return nil, duplicateProfileError(first, i)
			}
			paused[key] = i
			continue
		}
		if err := ready.check(i, m.current); err != nil {
			return nil, err
		}
		ready[m.current.identity] = i
	}
	return ready, nil
}

// A historical selection names the same saved row by both dial targets.
// Older writers could change just the profile spelling, so only a unique
// original dial (including its query) can link different histories.
func (t mountTable) pausedMatch(index int, choice mountTarget) (int, error) {
	match, count := -1, 0
	for i, target := range t.profiles {
		if !target.paused() {
			continue
		}
		if choice.paused() {
			if target.previous.dial != choice.previous.dial {
				continue
			}
			if target.current.dial == choice.current.dial {
				return i, nil
			}
			if choice.previous.dial == "" {
				continue
			}
		} else if !target.matches(choice.current.dial) {
			continue
		}
		match = i
		count++
	}
	if count > 1 {
		return -1, activeRelayError(index)
	}
	return match, nil
}

// Only a persisted explicit choice can resolve a legacy guest spelling.
// One-time overrides and newly added credentials cannot grant such consent.
func (v mountView) resolveGuests(c *Config) error {
	changed := false
	for i, b := range v.bindings[:len(v.selections)] {
		choice := v.selections[i]
		if b.ready || b.profile < 0 || choice.paused() || !addressOnly(c.Profiles[b.profile]) {
			continue
		}
		c.Profiles[b.profile].PublicURL = choice.current.base
		v.profiles[b.profile] = choice
		changed = true
	}
	if changed {
		_, err := v.resolve()
		return err
	}
	return nil
}

// A selection without a bound profile remains paused even when a resolved
// profile is one of its possible targets. It must be confirmed separately.
type selectionBinding struct {
	profile int
	ready   bool
}

type selectionBindings [relayprofile.MaximumEndpoints]selectionBinding

func (t mountTable) binding(i int) (selectionBinding, error) {
	choice := t.selections[i]
	if !choice.paused() {
		if profile := t.readyProfile(choice.current.dial); profile >= 0 {
			return selectionBinding{profile: profile, ready: true}, nil
		}
	}
	profile, err := t.pausedMatch(i, choice)
	return selectionBinding{profile: profile}, err
}

func (t mountTable) bind() (selectionBindings, error) {
	type reservation struct {
		candidate    int
		originalDial string
	}
	var bindings selectionBindings
	var selected [MaximumProfiles]bool
	held := make([]reservation, 0, relayprofile.MaximumEndpoints)
	for i, choice := range t.selections {
		b, err := t.binding(i)
		if err != nil {
			return bindings, err
		}
		bindings[i] = b
		if b.profile >= 0 {
			if selected[b.profile] {
				return bindings, activeRelayError(i)
			}
			selected[b.profile] = true
			continue
		}
		if !choice.paused() {
			return bindings, activeRelayError(i)
		}
		// A shared candidate can outlive several original profiles. Only
		// aliases of the same original dial at that candidate are duplicates.
		candidate := t.readyProfile(choice.previous.dial)
		if candidate < 0 {
			candidate = t.readyProfile(choice.current.dial)
		}
		key := reservation{candidate: candidate, originalDial: choice.previous.dial}
		if candidate < 0 || slices.Contains(held, key) {
			return bindings, activeRelayError(i)
		}
		held = append(held, key)
	}
	return bindings, nil
}

type mountView struct {
	mountTable
	ready    readyIdentities
	bindings selectionBindings
	reserved int
}

func (t mountTable) resolve() (mountView, error) {
	ready, err := t.indexProfiles()
	if err != nil {
		return mountView{}, err
	}
	bindings, err := t.bind()
	if err != nil {
		return mountView{}, err
	}
	v := mountView{mountTable: t, ready: ready, bindings: bindings}
	for _, b := range bindings[:len(t.selections)] {
		if !b.ready {
			v.reserved++
		}
	}
	return v, nil
}

func (c Config) mounts() (mountView, error) {
	t, err := c.parseMounts()
	if err != nil {
		return mountView{}, err
	}
	return t.resolve()
}

func (v mountView) selectionFor(profile int) int {
	return slices.IndexFunc(v.bindings[:len(v.selections)], func(b selectionBinding) bool { return b.profile == profile })
}

func (c Config) ProfileCount() int { return len(c.Profiles) }

// RelayInventory is the resolved view of saved profiles. Enabled follows
// selection order independently of the display order of Relays.
type RelayInventory struct {
	Relays        []RelayView
	Enabled       []EnabledRelay
	ReservedSlots int
	NeedsReview   bool
}

// The saved position stays attached to the selected spelling so diagnostics
// can identify the record even when the two URLs use different aliases.
type EnabledRelay struct {
	URL           string
	ProfileNumber int
}

func (r RelayInventory) EnabledURLs() []string {
	if len(r.Enabled) == 0 {
		return nil
	}
	urls := make([]string, len(r.Enabled))
	for i, relay := range r.Enabled {
		urls[i] = relay.URL
	}
	return urls
}

func (v mountView) relayViews(c Config) []RelayView {
	relays := make([]RelayView, 0, len(v.profiles))
	for i, m := range v.profiles {
		if m.paused() {
			continue
		}
		p := c.Profiles[i]
		relays = append(relays, RelayView{URL: p.PublicURL, Enabled: v.selectionFor(i) >= 0,
			ConsoleURL: p.ConsoleURL, OfferedFrontend: p.OfferedFrontend})
	}
	return relays
}

// Inventory does not evaluate interactive repairs for diagnostics or
// installation receipts. Neither is allowed to activate a paused selection.
func (c Config) Inventory() RelayInventory {
	v, err := c.mounts()
	if err != nil {
		return RelayInventory{ReservedSlots: len(c.SelectionOrder)}
	}
	result := RelayInventory{Relays: v.relayViews(c), ReservedSlots: v.reserved}
	result.NeedsReview = v.reserved > 0 || len(result.Relays) < len(c.Profiles)
	for i, m := range v.selections {
		if b := v.bindings[i]; b.ready {
			result.Enabled = append(result.Enabled, EnabledRelay{URL: m.current.base, ProfileNumber: b.profile + 1})
		}
	}
	return result
}

func (c Config) ReservedSlots() int { return c.Inventory().ReservedSlots }

// AvailableProfiles excludes unresolved credentials even if their current
// spelling would dial an explicitly authorized relay.
func (c Config) AvailableProfiles() []relayprofile.Candidate {
	t, err := c.profileMounts()
	if err != nil {
		return nil
	}
	ready := make([]relayprofile.Candidate, 0, len(c.Profiles))
	for i, m := range t.profiles {
		if !m.paused() {
			ready = append(ready, c.Profiles[i])
		}
	}
	return ready
}
