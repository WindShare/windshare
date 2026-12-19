package relaysetup

import (
	"context"
	"encoding/base64"
	"errors"
	"net/url"
	"strings"
	"time"

	"github.com/windshare/windshare/connectivity/publicdial"
	"github.com/windshare/windshare/core/urlhost"
)

const maximumInvitationBytes = 4096
const loginLookupTimeout = 4 * time.Second

// The browser controls its own DNS and redirects. Screen every locally
// returned address before offering an independent sign-in site. A missing
// account service must not prevent owner pairing or silently open it.
func (run *workflow) loginAvailable(ctx context.Context, pending *PendingSetup) bool {
	d, err := resolveDestination(pending.RelayURL, pending.AccountLoginPage)
	if err != nil {
		return false
	}
	if !d.delegated() {
		return true
	}
	page, _ := url.Parse(d.origin)
	lookup, cancel := context.WithTimeout(ctx, loginLookupTimeout)
	defer cancel()
	addresses, err := run.dependencies.LookupIP(lookup, "ip", page.Hostname())
	if err != nil || len(addresses) == 0 {
		return false
	}
	for _, ip := range addresses {
		if !(publicdial.Policy{}).Permits(ip) {
			return false
		}
	}
	return true
}

// ServiceLogin is a browser destination derived from discovery. The enrollment
// response supplies only the opaque invitation, never a replacement origin.
type ServiceLogin struct {
	URL  string `json:"url"`
	Host string `json:"host"`
}

func (pending *PendingSetup) serviceLogin(invitation string) (*ServiceLogin, error) {
	if invitation == "" || pending.AccountLoginPage == "" {
		return nil, nil
	}
	if len(invitation) > maximumInvitationBytes || strings.ContainsAny(invitation, "\r\n") || !validLoginPage(pending.RelayURL, pending.AccountLoginPage) {
		return nil, errors.New("invalid service account invitation")
	}
	if _, err := base64.RawURLEncoding.Strict().DecodeString(invitation); err != nil {
		return nil, errors.New("invalid service account invitation")
	}
	page, err := url.Parse(pending.AccountLoginPage)
	if err != nil {
		return nil, err
	}
	origin, err := urlhost.Origin(page)
	if err != nil {
		return nil, err
	}
	page.Host = strings.TrimPrefix(origin, page.Scheme+"://")
	page.Fragment = "invite=" + invitation
	return &ServiceLogin{URL: page.String(), Host: page.Host}, nil
}
