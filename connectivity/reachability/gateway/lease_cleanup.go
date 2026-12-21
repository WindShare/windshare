package gateway

import (
	"context"
	"errors"

	r "github.com/windshare/windshare/connectivity/reachability"
)

// Invalid installed resources lose publication authority even if best-effort
// deletion fails. Cleanup must outlive the demand that authorized creation.
func revokeInvalid(ctx context.Context, gateway r.Gateway, request r.Request, lease r.Lease) r.LeaseResult {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), r.DefaultOperationTimeout)
	defer cancel()
	err := gateway.Delete(cleanup, request, lease)
	cause := errors.Join(r.ErrLeaseLost, r.ErrInvalidResponse, err)
	if err == nil {
		return r.Lost(cause)
	}
	// Only an acknowledged grant reaches rollback. The server's term can
	// exceed the requested lifetime even though we cannot publish the lease.
	return r.UnresolvedWrite(r.MappingEvidence{
		Source: r.FailedMappingRollback, Lifetime: lease.Lifetime,
	}, cause)
}
