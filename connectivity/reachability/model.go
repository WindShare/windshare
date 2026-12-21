// Package reachability owns demand-bounded gateway leases, never ICE attempts.
package reachability

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"time"
)

type Protocol uint8

const (
	TCP Protocol = 6
	UDP Protocol = 17
)
const (
	// DefaultCapacity accommodates UDP+TCP endpoint demands across four full
	// paths (4 * 16 addresses * 2 protocols = 128), matching socketauthority.
	DefaultCapacity         = 128
	DefaultDemandTTL        = 60 * time.Second
	DefaultLeaseTTL         = 120 * time.Second
	DefaultHeadStart        = 2 * time.Second
	DefaultGrace            = 3 * time.Second
	DefaultOperationTimeout = 2 * time.Second
)

var (
	ErrInvalid         = errors.New("invalid reachability request")
	ErrCapacity        = errors.New("reachability capacity exhausted")
	ErrUnavailable     = errors.New("gateway capability unavailable")
	ErrInvalidResponse = errors.New("invalid gateway response")
	ErrClosed          = errors.New("reachability authority closed")
	// ErrLeaseLost means a renewal no longer authorizes the previous endpoint.
	// Other errors retain the previous lease only until its original expiry.
	ErrLeaseLost = errors.New("gateway lease lost")
	// ErrCreationUnconfirmed means a rule may still exist without a usable
	// lease. A wrapped cancellation alone cannot authorize another creation.
	ErrCreationUnconfirmed = errors.New("gateway creation unconfirmed")
	// ErrRenewalUnconfirmed marks an unusable renewal reply after any
	// protocol-specific verification. A transport timeout alone is transient.
	ErrRenewalUnconfirmed = errors.New("gateway renewal unconfirmed")
)

type Endpoint struct {
	Generation uint64
	Egress     string
	Local      netip.AddrPort
	Protocol   Protocol
}

// A zero Remote permits every peer. Restricted and wildcard permissions cannot
// be merged even when they expose the same external endpoint.
type Scope struct{ Remote netip.AddrPort }
type Request struct {
	Endpoint Endpoint
	Scope    Scope
	Lifetime time.Duration
}
type Lease struct {
	External        netip.AddrPort
	Lifetime        time.Duration
	GatewayID       string
	ResourceID      string
	Kind            string
	Token           any
	ServerEpoch     uint32
	ServerRestarted bool
}

// MappingCheck can only query the original mapping. Only (true, nil)
// proves absence. An unreadable entry never permits another write.
type MappingCheck func(context.Context) (absent bool, err error)

// MappingEvidence distinguishes a matching entry that might predate our
// write from a rule linked to the write by an acknowledgement or fresh marker.
type MappingEvidence uint8

const (
	UnattributedEntry MappingEvidence = iota
	FailedMappingRollback
)

// UnconfirmedMapping records a related rule after a rejected claim or a
// failed rollback. Zero denotes an explicitly permanent rule. Unknown
// lifetimes use ErrCreationUnconfirmed alone.
type UnconfirmedMapping struct {
	Evidence    MappingEvidence
	Lifetime    time.Duration
	CheckAbsent MappingCheck
	Cause       error
}

func (e *UnconfirmedMapping) Error() string {
	return fmt.Sprintf("%v: %v", ErrCreationUnconfirmed, e.Cause)
}
func (e *UnconfirmedMapping) Unwrap() error        { return e.Cause }
func (e *UnconfirmedMapping) Is(target error) bool { return target == ErrCreationUnconfirmed }

// Gateway implementations must respect context cancellation and support calls
// for independent resources concurrently. ErrCreationUnconfirmed opts a
// non-repeatable allocation into replay protection. A silent protocol probe
// alone must not prevent fallback to another supported protocol.
// ErrLeaseLost withdraws authority immediately. ErrRenewalUnconfirmed permits
// bounded retries until expiry.
type Gateway interface {
	Create(context.Context, Request) (Lease, error)
	Renew(context.Context, Request, Lease) (Lease, error)
	Delete(context.Context, Request, Lease) error
}
type Demand struct {
	ID          string
	Endpoint    Endpoint
	Scope       Scope
	Until       time.Time
	Content     bool
	Direct      bool
	RetainLease bool
}
type Fact struct {
	Endpoint  Endpoint
	Scope     Scope
	External  netip.AddrPort
	ExpiresAt time.Time
	Kind      string
	GatewayID string
}
type Event struct {
	Kind       string
	Endpoint   Endpoint
	Scope      Scope
	GatewayID  string
	RetryAfter time.Duration
	// CreationHold is the minimum delay for the affected router only.
	// Independent candidates may be ready now, or demand may end before retry.
	CreationHold    time.Duration
	Error           error
	ServerEpoch     uint32
	ServerRestarted bool
}

// ReconcileResult reports follow-up scheduling facts from one Reconcile pass.
type ReconcileResult struct {
	// FallbackPending is true when at least one still-needed resource failed a
	// gateway step and has another fallback gateway ready to try immediately.
	FallbackPending bool
}
type Config struct {
	Now              func() time.Time
	Gateways         []Gateway
	Capacity         int
	DemandTTL        time.Duration
	LeaseTTL         time.Duration
	HeadStart        time.Duration
	Grace            time.Duration
	OperationTimeout time.Duration
	// Observe receives Authority lifecycle events. Authority serializes its own
	// emissions, but callers sharing the same callback with Gateway instances
	// (such as gateway.Defaults) must make it concurrency-safe and non-blocking.
	Observe func(Event)
}

func validEndpoint(e Endpoint) bool {
	return e.Generation > 0 && e.Egress != "" && e.Local.IsValid() && e.Local.Port() != 0 && !e.Local.Addr().IsUnspecified() && !e.Local.Addr().IsMulticast() && (e.Protocol == UDP || e.Protocol == TCP)
}

var excludedPublic = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"), netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"), netip.MustParsePrefix("198.18.0.0/15"), netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"), netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("2001:db8::/32"), netip.MustParsePrefix("2001::/23"),
	netip.MustParsePrefix("2002::/16"), netip.MustParsePrefix("3fff::/20"),
}

// PublicAddress is deliberately stricter than netip.IsGlobalUnicast, which
// includes private and documentation addresses that cannot establish reachability.
func PublicAddress(address netip.Addr) bool {
	address = address.Unmap()
	if !address.IsGlobalUnicast() || address.IsPrivate() || address.IsLoopback() || address.IsLinkLocalUnicast() {
		return false
	}
	if address.Is6() && !netip.MustParsePrefix("2000::/3").Contains(address) {
		return false
	}
	for _, prefix := range excludedPublic {
		if prefix.Contains(address) {
			return false
		}
	}
	return true
}
