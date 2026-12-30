package networkendpoint

import (
	"strings"

	"github.com/windshare/windshare/core/diagnostics"
)

// DisplayRelayAddress is only for validated relay addresses. Routing queries
// can contain credentials. Keep the exact mount spelling, including escaped
// separators, without turning the result into a new dial or authorization target.
func DisplayRelayAddress(address string) string {
	base, _, _ := strings.Cut(address, "?")
	return base
}

// RelayDiagnosticFields distinguishes a hidden routing query from an absent
// one without retaining its names or values in the diagnostic stream.
func RelayDiagnosticFields(address string) diagnostics.Fields {
	base := DisplayRelayAddress(address)
	return diagnostics.Fields{
		"endpoint":  diagnostics.Text(base),
		"has_query": diagnostics.Bool(base != address),
	}
}

func RelayDiagnosticList(addresses []string) diagnostics.Value {
	items := make([]diagnostics.Value, len(addresses))
	for i, address := range addresses {
		items[i] = diagnostics.Text(DisplayRelayAddress(address))
	}
	return diagnostics.Array(items...)
}
