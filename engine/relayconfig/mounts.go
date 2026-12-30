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

func (t mountTable) pendingProfile(dial string) int {
	return slices.IndexFunc(t.profiles, func(m mountTarget) bool { return m.paused() && m.matches(dial) })
}

// A paused credential can coexist with a new authorization. Confirming it
// moves it into the ready namespace, including when the other relay is off.
type identityScope struct {
	identity string
	paused   bool
}
type mountIdentities map[identityScope]int

func (m mountTarget) scope() identityScope { return identityScope{m.current.identity, m.paused()} }

func (ids mountIdentities) check(index int, target mountTarget) error {
	if other, ok := ids[target.scope()]; ok && other != index {
		return duplicateProfileError(min(index, other), max(index, other))
	}
	return nil
}

// Direct matches take precedence. An older writer could change only the
// profile spelling, so a unique previous dial match also links paused rows.
// This link never supplies authority to a new dial target.
func (t mountTable) pausedMatch(index int, choice mountTarget) (int, error) {
	direct, historical := -1, -1
	ambiguous := false
	for i, target := range t.profiles {
		if !target.paused() {
			continue
		}
		if target.matches(choice.current.dial) {
			if direct >= 0 {
				return -1, activeRelayError(index)
			}
			direct = i
		} else if choice.paused() && choice.previous.dial != "" && target.previous.dial == choice.previous.dial {
			ambiguous = historical >= 0
			historical = i
		}
	}
	if direct >= 0 {
		return direct, nil
	}
	if ambiguous {
		return -1, activeRelayError(index)
	}
	return historical, nil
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
	var bindings selectionBindings
	var held [MaximumProfiles]bool
	for i, choice := range t.selections {
		b, err := t.binding(i)
		if err != nil {
			return bindings, err
		}
		for j, prior := range bindings[:i] {
			if b.profile >= 0 && b.profile == prior.profile {
				return bindings, activeRelayError(i)
			}
			if !b.ready && !prior.ready && choice.current.dial == t.selections[j].current.dial {
				return bindings, activeRelayError(i)
			}
		}
		bindings[i] = b
		if b.profile >= 0 {
			continue
		}
		if !choice.paused() {
			return bindings, activeRelayError(i)
		}
		// Two historical spellings of the same saved profile still
		// represent one paused selection.
		fallback := t.readyProfile(choice.current.dial)
		if fallback < 0 {
			fallback = t.readyProfile(choice.previous.dial)
		}
		if fallback < 0 || held[fallback] {
			return bindings, activeRelayError(i)
		}
		held[fallback] = true
	}
	return bindings, nil
}

type mountView struct {
	mountTable
	identities mountIdentities
	bindings   selectionBindings
	reserved   int
}

func (t mountTable) resolve() (mountView, error) {
	ids := make(mountIdentities, len(t.profiles))
	for i, target := range t.profiles {
		if err := ids.check(i, target); err != nil {
			return mountView{}, err
		}
		ids[target.scope()] = i
	}
	bindings, err := t.bind()
	if err != nil {
		return mountView{}, err
	}
	v := mountView{mountTable: t, identities: ids, bindings: bindings}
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
