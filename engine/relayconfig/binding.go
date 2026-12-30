package relayconfig

import (
	"fmt"
	"strings"

	"github.com/windshare/windshare/core/networkendpoint"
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
	endpoint, err := networkendpoint.NormalizeRelay(address)
	if err != nil {
		return ""
	}
	i := config.profileIndexByDialURL(endpoint.DialURL)
	if i < 0 {
		if p := config.pendingProfile(endpoint.DialURL); p != nil {
			// An unresolved profile can match two targets. Approval to add a
			// fresh credential at one must never be valid for the other.
			return pairingRevisionPrefix + "pending:" + revisionDigest(struct {
				DialURL string
				Profile savedRelay
			}{endpoint.DialURL, p.profile})
		}
		// A first installation has no prior authority. The claim already
		// binds its mount, so the only precondition here is still absent.
		return pairingRevisionPrefix + "absent"
	}
	p := config.Profiles[i]
	return pairingRevisionPrefix + revisionDigest(profileBinding{
		DialURL: endpoint.DialURL, AccessKey: p.AccessKey, Role: p.Role, Node: p.Node,
		ConsoleURL: p.ConsoleURL, OfferedFrontend: p.OfferedFrontend, ManagedTurn: p.ManagedTurn,
	})
}

// RestoreRelayRevision upgrades a native receipt only if its original
// single-profile document still matches. Never rebase a stale approval.
func (config Config) RestoreRelayRevision(address, recorded string) string {
	if strings.HasPrefix(recorded, pairingRevisionPrefix) {
		return recorded
	}
	var original Config
	if i := config.profileIndex(address); i >= 0 {
		original.Profiles = config.Profiles[i : i+1]
	} else if ep, err := networkendpoint.NormalizeRelay(address); err == nil && config.pendingProfile(ep.DialURL) != nil {
		return recorded
	}
	if recorded != original.SettingsRevision() {
		return recorded
	}
	return config.RelayRevision(address)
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
