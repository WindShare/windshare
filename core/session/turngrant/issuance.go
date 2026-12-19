// Package turngrant defines the session's network-independent credential issuance contract.
package turngrant

import (
	"context"
	"time"

	p "github.com/windshare/windshare/core/session/protocolsession"
)

// RenewalLead leaves a quarter of a short credential's lifetime for renewal
// while avoiding unnecessary issuance early in a long-lived grant.
func RenewalLead(lifetime time.Duration) time.Duration {
	return min(lifetime/4, 30*time.Second)
}

type Credential struct {
	ServiceID          string
	Role               p.TURNRole
	URLs               []string
	Username, Password string
	// The issuer owns expiry. Waiting for sibling issuers cannot extend a credential.
	// A zero deadline is reserved for explicitly static credentials.
	ExpiresAt time.Time
}

// A quota rejection leaves an early rotation outstanding. A zero deadline
// uses the normal bounded backoff when the issuer supplied no delay.
type QuotaDenied struct{ Until time.Time }

func (*QuotaDenied) Error() string { return "TURN issuer rate limited" }

type FetchCredential func() (Credential, error)

// SessionCredentials owns both reuse decisions and in-flight acquisition.
// A provider may share availability across sessions, never their credentials.
type SessionCredentials interface {
	CanReuse(service string) bool
	Acquire(context.Context, string, FetchCredential) (Credential, error)
}

type IssueRequest struct {
	Trace      Trace
	Mode       p.TURNMode
	ServiceIDs []string
	Session    SessionCredentials
	// Full demands share the session's issuer schedule across modes.
	// A targeted renewal already has a single retry owner at the receiver.
	Retries *IssuerRetries
}

func (r IssueRequest) CanReuse(service string) bool {
	return r.Session != nil && r.Session.CanReuse(service)
}

type Recheck struct {
	Parallel, Fallback time.Time
}

type IssueResult struct {
	Recheck  Recheck
	Retained []string
	Status   p.TURNStatus
	// A confirmed fallback is currently eligible for selection or reuse.
	HasFallback bool
	Credentials []Credential
}
