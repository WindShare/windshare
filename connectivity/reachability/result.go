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
)

// MappingEvidence survives cancellation and loss of the lease. UnknownWrite
// has no observed lifetime. For an observed rule only, zero means permanent.
type MappingEvidence struct {
	Source      MappingSource
	Lifetime    time.Duration
	CheckAbsent MappingCheck
}

// PortConflict identifies an occupied external port independently of whether
// our write landed. Only a read of the original mapping can clear it.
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

// LeaseResult separates the right to publish from evidence that another
// allocation could duplicate a write. Err is diagnostic only.
type LeaseResult struct {
	Status      LeaseStatus
	Retry       RenewalRetry
	Lease       Lease
	Outstanding *MappingEvidence
	Conflict    *PortConflict
	Router      RouterSelection
	Err         error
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
