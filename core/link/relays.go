package link

import (
	"net/url"
	"slices"
	"strings"

	"github.com/windshare/windshare/core/nodedirectory"
	"github.com/windshare/windshare/core/urlhost"
)

const (
	relayParam = "r"
	nodeParam  = "n"
	// A lone hyphen cannot be a DNS label and survives both query serialization
	// and autolinkers that trim a final period after the key has been removed.
	originRelayHint   = "-"
	MaximumRelayHints = 8
)

func parseRelayHints(page *url.URL, query url.Values) ([]string, []string, error) {
	relays, aliases := query[relayParam], query[nodeParam]
	if err := validateHints(relays, aliases); err != nil {
		return nil, nil, err
	}
	// A pasted link keeps its own origin even when opened in a different frontend.
	if len(relays) == 0 && len(aliases) == 0 {
		relays = []string{originRelayHint}
	}
	for i, hint := range relays {
		switch {
		case hint == originRelayHint:
			relays[i] = urlOrigin(page)
		case !strings.Contains(hint, "://"):
			relays[i] = "https://" + hint
		}
	}
	return relays, aliases, nil
}

func validateHints(relays, aliases []string) error {
	if len(relays)+len(aliases) > MaximumRelayHints {
		return ErrMalformedLink
	}
	seen := map[string]bool{}
	for _, alias := range aliases {
		if !nodedirectory.ValidAlias(alias) || seen[alias] {
			return ErrMalformedLink
		}
		seen[alias] = true
	}
	if slices.Contains(relays, "") {
		return ErrMalformedLink
	}
	return nil
}

func relayHints(page *url.URL, capability Link) (url.Values, error) {
	if err := validateHints(capability.Relays, capability.NodeAliases); err != nil {
		return nil, err
	}
	query := url.Values{}
	for _, alias := range capability.NodeAliases {
		query.Add(nodeParam, alias)
	}
	pageOrigin := urlOrigin(page)
	for _, relay := range capability.Relays {
		// Link stores resolved bases. Accepting a wire marker here would silently
		// retarget the same selection when publishing an alternate frontend.
		if relay == originRelayHint {
			return nil, ErrMalformedLink
		}
		hint := encodeRelayHint(relay, pageOrigin)
		if hint == originRelayHint && len(capability.Relays) == 1 && len(capability.NodeAliases) == 0 {
			continue
		}
		query.Add(relayParam, hint)
	}
	return query, nil
}

var browserPathEscapes = strings.NewReplacer("|", "%7C", "^", "%5E")

func encodeRelayHint(raw, pageOrigin string) string {
	// A path or query can select a different service on the same origin.
	relay, err := url.Parse(raw)
	// Browser URL parsers disagree on these literals. Only the path needs
	// escaping, since the routing query is opaque and must survive verbatim.
	if err == nil && relay.Host != "" && strings.ContainsAny(relay.RawPath, "|^") {
		base, _, _ := strings.Cut(raw, "?")
		return browserPathEscapes.Replace(base) + raw[len(base):]
	}
	if err != nil || relay.Host == "" || relay.Host == originRelayHint || relay.User != nil ||
		relay.RawQuery != "" || relay.ForceQuery || strings.ContainsRune(raw, '#') ||
		(relay.EscapedPath() != "" && relay.EscapedPath() != "/") {
		return raw
	}
	scheme := relay.Scheme
	switch relay.Scheme {
	case "ws":
		relay.Scheme = "http"
	case "wss":
		relay.Scheme = "https"
	}
	if origin, err := urlhost.Origin(relay); err == nil && origin == pageOrigin {
		return originRelayHint
	}
	if scheme == "https" {
		return relay.Host
	}
	return raw
}

func urlOrigin(u *url.URL) string {
	if origin, err := urlhost.Origin(u); err == nil {
		return origin
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	if strings.ContainsRune(host, ':') {
		host = "[" + host + "]"
	}
	if port := u.Port(); port != "" {
		host += ":" + port
	}
	origin := url.URL{Scheme: scheme, Host: host}
	return origin.String()
}
