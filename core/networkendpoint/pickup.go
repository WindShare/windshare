package networkendpoint

import (
	"encoding/json"
	"net/url"
	"strings"
	"unicode/utf8"
)

// PickupNetwork is release configuration, independent of the relay set.
// Only a pinned entry may use a pairing service on another origin.
type PickupNetwork struct {
	Primary, Backup, Service string
}

// PickupRoute is derived from the published frontend base, never a share link.
type PickupRoute struct {
	PageURL      string
	DiscoveryURL string
	pinned       Pairing
	origin       string
	mount        string
}

// Pinned identifies the release-configured service. A discovery document
// cannot opt into official account credentials, even at the same origin.
func (r PickupRoute) Pinned() bool { return r.pinned.BaseURL != "" }

func pickupBase(raw string) (string, error) {
	scheme, _, _ := strings.Cut(raw, ":")
	if !strings.EqualFold(scheme, "https") && !strings.EqualFold(scheme, "http") {
		return "", ErrInvalid
	}
	endpoint, err := NormalizePairing(raw)
	return endpoint.BaseURL, err
}

func (n PickupNetwork) Route(frontend string) (PickupRoute, error) {
	base, err := pickupBase(frontend)
	if err != nil {
		return PickupRoute{}, err
	}
	page := base + "/p"
	for _, candidate := range [...]string{n.Primary, n.Backup} {
		if canonical, err := pickupBase(candidate); err == nil && canonical == base && n.Service != "" {
			service, err := NormalizePairing(n.Service)
			if err != nil {
				return PickupRoute{}, err
			}
			return PickupRoute{PageURL: page, pinned: service}, nil
		}
	}
	u, _ := url.Parse(base)
	origin := u.Scheme + "://" + u.Host
	mount := strings.TrimPrefix(base, origin)
	if mount == "" {
		mount = "/"
	}
	return PickupRoute{PageURL: page, origin: origin, mount: mount, DiscoveryURL: origin + "/.well-known/windshare"}, nil
}

// Resolve selects only this frontend's declaration in the origin-wide document.
// No alias, relative URL or normalization may silently select another mount.
func (r PickupRoute) Resolve(document []byte) (Pairing, error) {
	if r.pinned.BaseURL != "" {
		return r.pinned, nil
	}
	var fields, mounts map[string]json.RawMessage
	var path string
	if r.origin == "" || !utf8.Valid(document) || json.Unmarshal(document, &fields) != nil ||
		json.Unmarshal(fields["pairing"], &mounts) != nil || json.Unmarshal(mounts[r.mount], &path) != nil ||
		!strings.HasPrefix(path, "/") || strings.HasSuffix(path, "/") {
		return Pairing{}, ErrInvalid
	}
	address := r.origin + path
	endpoint, err := NormalizePairing(address)
	if err != nil || endpoint.BaseURL != address {
		return Pairing{}, ErrInvalid
	}
	return endpoint, nil
}
