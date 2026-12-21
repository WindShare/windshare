package reachability

import (
	"net/netip"
	"time"
)

// LeaseStatus describes publication authority. Only a confirmed reply can
// extend a term. A transient failure keeps any existing term unchanged.
type LeaseStatus uint8

const (
	LeaseUnchanged LeaseStatus = iota
	LeaseGranted
	LeaseLost
)

// RenewalRetry controls scheduling while the original grant is live.
// A lost reply and an inconclusive readback can leave the same evidence
// while requiring different retry cadences.
type RenewalRetry uint8

const (
	RetryNormally RenewalRetry = iota
	RetryWithBackoff
)

// MappingSource describes how a remaining rule relates to the attempted write.
type MappingSource uint8

const (
	UnknownWrite MappingSource = iota
	UnattributedEntry
	FailedMappingRollback
	// A confirmed grant can outlive the deadline for safe publication.
	expiredGrant
)

// MappingEvidence survives cancellation and loss of the lease. UnknownWrite
// has no observed lifetime. For an observed rule only, zero means permanent.
type MappingEvidence struct {
	Source      MappingSource
	Lifetime    time.Duration
	CheckAbsent MappingCheck
}

// ServicePort names one reservation on the selected router and transport.
// Independent WAN services may each accept the same external port.
type ServicePort struct {
	ServiceID    string
	ExternalPort uint16
}

// A refusal or an occupied entry rules out one service port. Neither
// authorizes a delete or implies an in-flight write to the same resource.
type PortRejection struct {
	ServicePort
	CheckAbsent MappingCheck
}

// PortConflict means a write and its readback disagree on the target.
// Reusing the resource itself is unsafe until the original entry is gone.
type PortConflict struct {
	ExternalPort uint16
	CheckAbsent  MappingCheck
}

// RouterSelection pins a multi-router operation to its actual control
// endpoint and the aliases admitted with it, even after a catalog refresh.
type RouterSelection struct {
	Server netip.AddrPort
	Group  RouterGroup
}

// A validated reply can prove loss of gateway state even when the operation
// yields no publishable lease. Epoch zero is valid immediately after a reset.
type ServerRestart struct {
	GatewayID     string
	ObservedEpoch uint32
	// A drop within this operation bounds the reset. Zero means the only
	// earlier sample came from a previous lease, possibly many seconds ago.
	BeforeEpoch uint32
}

// LeaseResult separates the right to publish from evidence that another
// allocation could duplicate a write. Err is diagnostic only.
type LeaseResult struct {
	Status        LeaseStatus
	Retry         RenewalRetry
	Lease         Lease
	Restart       *ServerRestart
	Outstanding   *MappingEvidence
	DisputedPort  *PortConflict
	RejectedPorts []PortRejection
	Router        RouterSelection
	Err           error
}

// UnconfirmedRenewal preserves the existing grant without extending it.
func UnconfirmedRenewal(err error, retry RenewalRetry) LeaseResult {
	return LeaseResult{
		Status: LeaseUnchanged, Retry: retry, Err: err,
		Outstanding: &MappingEvidence{Source: UnknownWrite},
	}
}

func Granted(lease Lease) LeaseResult {
	return LeaseResult{Status: LeaseGranted, Lease: lease}
}

func Failed(err error) LeaseResult {
	return LeaseResult{Status: LeaseUnchanged, Err: err}
}

func Lost(err error) LeaseResult {
	return LeaseResult{Status: LeaseLost, Err: err}
}

// UnresolvedWrite covers both creation and renewal. Neither an old handle
// nor the possibly installed rule is safe to publish or revoke.
func UnresolvedWrite(evidence MappingEvidence, err error) LeaseResult {
	return LeaseResult{Status: LeaseLost, Outstanding: &evidence, Err: err}
}
