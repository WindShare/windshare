package relayconfig

import (
	"fmt"
	"slices"
	"strings"

	"github.com/windshare/windshare/engine/relayprofile"
)

const pairingRevisionPrefix = "relay:"

// Only the dial target and fields a pairing can replace belong in the
// approval check. In particular, the routing query matters and the address
// spelling, selection order and storage format do not.
type profileBinding struct {
	DialURL         string
	AccessKey       string
	Role            relayprofile.CredentialRole
	Node            relayprofile.NodeIdentity
	ConsoleURL      string
	OfferedFrontend string
	ManagedTurn     bool
}

func (config Config) RelayRevision(address string) string {
	ep, err := parseEndpoint(address)
	if err != nil {
		return ""
	}
	table, err := config.profileMounts()
	if err != nil {
		return ""
	}
	return config.relayRevision(table, ep.dial)
}

func (config Config) relayRevision(table mountTable, dial string) string {
	if dial == "" {
		return ""
	}
	i := table.readyProfile(dial)
	if i < 0 {
		if pending := table.pendingProfiles(dial); len(pending) > 0 {
			return pairingRevisionPrefix + "pending:" + config.pendingRevision(dial, pending)
		}
		// A first installation has no prior authority. The claim already
		// binds its mount, so the only precondition here is still absent.
		return pairingRevisionPrefix + "absent"
	}
	p := config.Profiles[i]
	return pairingRevisionPrefix + revisionDigest(profileBinding{
		DialURL: dial, AccessKey: p.AccessKey, Role: p.Role, Node: p.Node,
		ConsoleURL: p.ConsoleURL, OfferedFrontend: p.OfferedFrontend, ManagedTurn: p.ManagedTurn,
	})
}

// A new pairing at a shared address must observe changes to any matching
// credential. Neither the first row nor the order of the rows has authority.
func (config Config) pendingRevision(dial string, pending []int) string {
	revisions := make([]string, len(pending))
	for j, i := range pending {
		revisions[j] = revisionDigest(struct {
			DialURL string
			Profile savedRelay
		}{dial, savedProfile(config.Profiles[i])})
	}
	if len(revisions) == 1 {
		return revisions[0]
	}
	slices.Sort(revisions)
	return revisionDigest(revisions)
}

// RestoreRelayRevision upgrades a native receipt only if its original
// single-profile document still matches. Never rebase a stale approval.
func (config Config) RestoreRelayRevision(address, recorded string) string {
	if strings.HasPrefix(recorded, pairingRevisionPrefix) {
		return recorded
	}
	ep, err := parseEndpoint(address)
	if err != nil {
		return recorded
	}
	table, err := config.profileMounts()
	if err != nil {
		return recorded
	}
	var original Config
	if i := table.readyProfile(ep.dial); i >= 0 {
		original.Profiles = config.Profiles[i : i+1]
	} else if len(table.pendingProfiles(ep.dial)) > 0 {
		return recorded
	}
	if recorded != original.SettingsRevision() {
		return recorded
	}
	return config.relayRevision(table, ep.dial)
}

func ambiguousMountError(field string) error {
	return configDiagnosticError{
		field: field, reason: ReasonAmbiguousRelayMount,
		detail: fmt.Sprintf("%s needs confirmation. Review the previous address in relay settings or remove it and authorize a new address", field),
	}
}

func duplicateProfileError(first, second int) error {
	field := fmt.Sprintf("profiles[%d].url, profiles[%d].url", first, second)
	return configDiagnosticError{
		field: field, reason: ReasonDuplicateRelayIdentity, cause: ErrDuplicateRelayIdentity,
		detail: fmt.Sprintf("%s: %s. Keep one profile for this mount", field, ErrDuplicateRelayIdentity),
	}
}

func activeRelayError(index int) error {
	field := fmt.Sprintf("active_relays[%d]", index)
	return configDiagnosticError{
		field: field, reason: ReasonActiveRelaySelection,
		detail: fmt.Sprintf("%s must match a saved profiles[].url, including its path and query. Select each relay only once", field),
	}
}
