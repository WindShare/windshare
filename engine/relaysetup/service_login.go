package relaysetup

import (
	"context"
	"encoding/base64"
	"errors"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/windshare/windshare/connectivity/publicdial"
	"github.com/windshare/windshare/core/urlhost"
)

const maximumInvitationBytes = 4096
const loginLookupTimeout = 4 * time.Second

// The browser controls its own DNS and redirects. Screen every locally
// returned address before offering an independent sign-in site.
func (run *workflow) loginAvailable(ctx context.Context, hostname string) bool {
	lookup, cancel := context.WithTimeout(ctx, loginLookupTimeout)
	defer cancel()
	addresses, err := run.dependencies.LookupIP(lookup, "ip", hostname)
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

type LoginStatus string

const (
	LoginChecking    LoginStatus = "checking"
	LoginAvailable   LoginStatus = "available"
	LoginUnavailable LoginStatus = "unavailable"
)

// ServiceLogin is a browser destination derived from discovery. The enrollment
// response supplies only the opaque invitation, never a replacement origin.
type ServiceLogin struct {
	Status LoginStatus `json:"status"`
	URL    string      `json:"url,omitempty"`
	Host   string      `json:"host,omitempty"`
}

// A missing offer means owner-only pairing. Keep a rejected offer without
// its unusable token so that recovery never treats it as owner-only.
type accountOffer struct {
	Invitation string `json:"invitation,omitempty"`
}

func (pending *PendingSetup) offeredLogin(offer *accountOffer) (*ServiceLogin, error) {
	if offer == nil {
		return nil, nil
	}
	if offer.Invitation == "" {
		return &ServiceLogin{Status: LoginUnavailable}, nil
	}
	return pending.serviceLogin(offer.Invitation)
}

func (pending *PendingSetup) serviceLogin(invitation string) (*ServiceLogin, error) {
	if invitation == "" || pending.AccountLoginPage == "" || len(invitation) > maximumInvitationBytes || strings.ContainsAny(invitation, "\r\n") || !validLoginPage(pending.RelayURL, pending.AccountLoginPage) {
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
	return &ServiceLogin{Status: LoginAvailable, URL: page.String(), Host: page.Host}, nil
}

// Start owner approval immediately. A delegated account site is a second
// choice only after the resolver has screened it. Each event is immutable.
func (run *workflow) awaitApproval(ctx context.Context, pending *PendingSetup, source ApprovalSource, progress func(Progress)) (Snapshot, error) {
	enrolled := pending.enrollment()
	approval := func(login *ServiceLogin) Progress {
		return Progress{
			Stage: "approval_required", OperationID: pending.OperationID, EnrollmentID: enrolled.ID,
			Approval: &DeviceApproval{
				Source: source, VerificationURL: enrolled.VerificationURL, UserCode: enrolled.UserCode,
				GuestAvailable: pending.GuestAvailable, ServiceLogin: login,
			},
		}
	}
	login, err := pending.offeredLogin(enrolled.Account)
	if err != nil {
		return Snapshot{}, err
	}
	if login == nil || login.Status != LoginAvailable {
		run.emit(progress, approval(login))
		return run.awaitCredential(ctx, pending, progress)
	}
	d, err := resolveDestination(pending.RelayURL, pending.AccountLoginPage)
	if err != nil {
		return Snapshot{}, err
	}
	if !d.delegated() {
		run.emit(progress, approval(login))
		return run.awaitCredential(ctx, pending, progress)
	}

	// Serialize callbacks even while polling and DNS are in flight together.
	// Join the lookup before installing so it cannot resurrect an old approval.
	lookup, cancel := context.WithCancel(ctx)
	var mu sync.Mutex
	report := func(event Progress) {
		mu.Lock()
		defer mu.Unlock()
		if progress != nil && lookup.Err() == nil {
			progress(event)
		}
	}
	var checks sync.WaitGroup
	defer func() {
		cancel()
		checks.Wait()
	}()
	run.emit(report, approval(&ServiceLogin{Status: LoginChecking}))
	if err := ctx.Err(); err != nil {
		return Snapshot{}, err
	}
	checks.Go(func() {
		page, _ := url.Parse(d.origin)
		available := run.loginAvailable(lookup, page.Hostname())
		if lookup.Err() != nil {
			return
		}
		if !available {
			run.dependencies.Log.Warn("relay_account_login_unavailable", "operation_id", pending.OperationID, "login_host", login.Host)
			run.emit(report, approval(&ServiceLogin{Status: LoginUnavailable}))
			return
		}
		run.emit(report, approval(login))
	})
	return run.awaitCredential(ctx, pending, report)
}
