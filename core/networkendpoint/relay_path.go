package networkendpoint

import (
	"net/url"
	"strings"
)

// ExplicitRelayBase makes a validated address safe to persist with a new
// authorization. Keep readable paths when net/url already agrees on the route.
// Rewriting an existing grant would silently authorize a different service.
func ExplicitRelayBase(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.RawPath == "" {
		return raw
	}
	path := escapedServicePath(*u)
	if path == u.EscapedPath() {
		return raw
	}
	base, _, _ := strings.Cut(raw, "?")
	return strings.TrimSuffix(base, u.RawPath) + path + raw[len(base):]
}
