package relayconfig

import (
	"fmt"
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
		if i := table.pendingProfile(dial); i >= 0 {
			// An unresolved profile can match two targets. Approval to add a
			// fresh credential at one must never be valid for the other.
			return pairingRevisionPrefix + "pending:" + revisionDigest(struct {
				DialURL string
				Profile savedRelay
			}{dial, savedProfile(config.Profiles[i])})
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
	} else if table.pendingProfile(ep.dial) >= 0 {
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
