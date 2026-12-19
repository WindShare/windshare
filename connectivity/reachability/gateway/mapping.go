package gateway

import (
	"math"
	"time"

	r "github.com/windshare/windshare/connectivity/reachability"
)

type mappingOperation uint8

const (
	leaseMapping mappingOperation = iota
	deleteMapping
)

// PCP and NAT-PMP both reserve zero seconds for deletion. Truncating or
// overflowing a requested lease must never silently revoke an existing one.
func (op mappingOperation) lifetimeSeconds(lifetime time.Duration) (uint32, error) {
	if op == deleteMapping {
		return 0, nil
	}
	seconds := lifetime / time.Second
	if op != leaseMapping || seconds < 1 || seconds > math.MaxUint32 {
		return 0, r.ErrInvalid
	}
	return uint32(seconds), nil
}
