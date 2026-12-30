package relayconfig

import (
	"fmt"
	"net/url"
	"strings"

	"github.com/windshare/windshare/core/networkendpoint"
)

type documentSource uint8

const (
	localSettings documentSource = iota
	portableImport
)

// RestoreRelayBase pins a local record to the mount that originally received
// its credentials. Old writers stored literal paths but dialed EscapedPath.
// New records already contain the wire spelling. Never try both targets.
func RestoreRelayBase(raw string) string {
	wire := networkendpoint.EscapeRelayBasePath(raw)
	if wire == raw {
		return raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.RawPath == "" || u.Host == "" || u.Opaque != "" {
		return raw
	}
	head, _, _ := strings.Cut(raw, "?")
	bound := strings.TrimSuffix(head, u.RawPath) + u.EscapedPath() + raw[len(head):]
	if bound == wire {
		return raw
	}
	return bound
}

func ambiguousImportError(field string) error {
	return configDiagnosticError{
		field:  field,
		detail: fmt.Sprintf("%s has an ambiguous relay path. Use the percent-encoded mount from the relay's advertised URL in both profiles and active_relays", field),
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
