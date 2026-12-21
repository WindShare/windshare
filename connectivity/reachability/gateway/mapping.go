package gateway

import (
	"errors"
	"math"
	"time"

	r "github.com/windshare/windshare/connectivity/reachability"
)

type mappingOperation uint8

const (
	createMapping mappingOperation = iota
	renewMapping
	deleteMapping
)

// PCP and NAT-PMP both reserve zero seconds for deletion. Truncating or
// overflowing a requested lease must never silently revoke an existing one.
func (op mappingOperation) lifetimeSeconds(lifetime time.Duration) (uint32, error) {
	if op == deleteMapping {
		return 0, nil
	}
	seconds := lifetime / time.Second
	if (op != createMapping && op != renewMapping) || seconds < 1 || seconds > math.MaxUint32 {
		return 0, r.ErrInvalid
	}
	return uint32(seconds), nil
}

// Silence on a first probe must allow protocol fallback. Once a mapping
// exists, losing a MAP reply can hide an extension of that same rule.
func (op mappingOperation) failure(err error) r.LeaseResult {
	if op != renewMapping || errors.Is(err, errDatagramNotSent) || errors.Is(err, r.ErrUnavailable) || errors.Is(err, r.ErrInvalid) {
		return r.Failed(err)
	}
	return r.UnconfirmedRenewal(err, r.RetryNormally)
}
