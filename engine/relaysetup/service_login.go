package relaysetup

import (
	"context"
	"encoding/base64"
	"errors"
	"net"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/windshare/windshare/connectivity/publicdial"
	"github.com/windshare/windshare/core/urlhost"
)

const (
	maximumInvitationBytes = 4096
	loginLookupTimeout     = 4 * time.Second
	loginLookupRetryDelay  = time.Second
)

type loginLookupResult string

const (
	loginHostAllowed    loginLookupResult = "allowed"
	loginHostBlocked    loginLookupResult = "blocked_address"
	loginDNSTemporary   loginLookupResult = "temporary_dns_failure"
	loginDNSUnavailable loginLookupResult = "dns_unavailable"
	loginLookupExpired  loginLookupResult = "lookup_deadline"
)

// The browser controls its own DNS and redirects. Screen every locally
// returned address before offering an independent sign-in site.
func (run *Service) lookupLoginHost(ctx context.Context, hostname string) loginLookupResult {
	addresses, err := run.dependencies.LookupIP(ctx, "ip", hostname)
	for _, ip := range addresses {
		if !(publicdial.Policy{}).Permits(ip) {
			return loginHostBlocked
		}
	}
	if dns, ok := errors.AsType[*net.DNSError](err); ok && !dns.IsNotFound && dns.Temporary() {
		return loginDNSTemporary
	}
	if err != nil || len(addresses) == 0 {
		return loginDNSUnavailable
	}
	return loginHostAllowed
}

func (run *Service) loginAvailable(ctx context.Context, operationID string, page *url.URL) bool {
	// An optional sign-in link gets one time budget, including the retry delay.
	lookup, cancel := context.WithTimeout(ctx, loginLookupTimeout)
	defer cancel()
	if lookup.Err() != nil {
		return false
	}

	attempts := 1
	result := run.lookupLoginHost(lookup, page.Hostname())
	if result == loginDNSTemporary && lookup.Err() == nil {
		run.dependencies.Log.Info("relay_account_login_retry", "operation_id", operationID,
			"login_host", page.Host, "attempt", attempts, "reason", result, "retry_after", loginLookupRetryDelay)
		if err := run.dependencies.Wait(lookup, loginLookupRetryDelay); err == nil && lookup.Err() == nil {
			attempts++
			result = run.lookupLoginHost(lookup, page.Hostname())
		}
	}
	if ctx.Err() != nil {
		return false
	}
	if lookup.Err() != nil {
		result = loginLookupExpired
	}
	if result != loginHostAllowed {
		run.dependencies.Log.Warn("relay_account_login_unavailable", "operation_id", operationID,
			"login_host", page.Host, "attempts", attempts, "reason", result)
		return false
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
// its unusable token so it never appears as owner-only.
type accountOffer struct {
	Invitation string `json:"invitation,omitempty"`
}

func (pending *browserPairing) offeredLogin(offer *accountOffer) (*ServiceLogin, error) {
	if offer == nil {
		return nil, nil
	}
	if offer.Invitation == "" {
		return &ServiceLogin{Status: LoginUnavailable}, nil
	}
	return pending.serviceLogin(offer.Invitation)
}

func (pending *browserPairing) serviceLogin(invitation string) (*ServiceLogin, error) {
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

func (run *Service) awaitApproval(ctx context.Context, pending *browserPairing, progress func(Progress)) (*installationRecord, error) {
	if !pending.GuestAvailable {
		return run.pollApproval(ctx, pending, nil, progress)
	}
	// A guest choice can stop an in-flight claim, but must leave the parent
	// available for rediscovery and the version-checked local commit.
	polling, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	chooseGuest := func() bool {
		stop(errGuestSelected)
		return errors.Is(context.Cause(polling), errGuestSelected)
	}
	claimed, err := run.pollApproval(polling, pending, chooseGuest, progress)
	// A durable claim wins a simultaneous click. Its confirmation must run
	// under the original setup context, independent of the expired prompt.
	if errors.Is(err, context.Canceled) && errors.Is(context.Cause(polling), errGuestSelected) {
		return nil, errGuestSelected
	}
	return claimed, err
}

// Only public delegations need DNS screening. The owner can approve the
// device immediately, even while that check is pending.
func (run *Service) pollApproval(ctx context.Context, pending *browserPairing, chooseGuest func() bool, progress func(Progress)) (*installationRecord, error) {
	enrolled := pending.Enrollment
	approval := func(login *ServiceLogin) Progress {
		return Progress{
			Stage: "approval_required", OperationID: pending.OperationID, EnrollmentID: enrolled.ID,
			Approval: &DeviceApproval{
				VerificationURL: enrolled.VerificationURL, UserCode: enrolled.UserCode,
				ConnectAsGuest: chooseGuest, ServiceLogin: login,
			},
		}
	}
	login, err := pending.offeredLogin(enrolled.Account)
	if err != nil {
		return nil, err
	}
	if login == nil || login.Status != LoginAvailable {
		run.emit(progress, approval(login))
		return run.awaitCredential(ctx, pending, progress)
	}
	d, err := resolveDestination(pending.RelayURL, pending.AccountLoginPage)
	if err != nil {
		return nil, err
	}
	if !d.publicDelegation() {
		run.emit(progress, approval(login))
		return run.awaitCredential(ctx, pending, progress)
	}

	// Serialize callbacks even while polling and DNS are in flight together.
	// Join the lookup before installing so it cannot resurrect an old approval.
	remaining := time.UnixMilli(enrolled.ExpiresAt).Sub(run.dependencies.Now())
	lookup, cancel := context.WithTimeout(ctx, remaining)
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
		return nil, err
	}
	checks.Go(func() {
		page, _ := url.Parse(d.origin)
		available := run.loginAvailable(lookup, pending.OperationID, page)
		if lookup.Err() != nil {
			return
		}
		if !available {
			run.emit(report, approval(&ServiceLogin{Status: LoginUnavailable}))
			return
		}
		run.emit(report, approval(login))
	})
	return run.awaitCredential(ctx, pending, report)
}
