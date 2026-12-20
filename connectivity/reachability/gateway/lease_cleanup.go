package gateway

import (
	"context"
	"errors"

	r "github.com/windshare/windshare/connectivity/reachability"
)

// Publication authority ends even when deletion fails. Callers deciding
// whether another write is safe need the deletion result separately.
var errInvalidLease = errors.Join(r.ErrLeaseLost, r.ErrInvalidResponse)

func revokeInvalid(ctx context.Context, gateway r.Gateway, request r.Request, lease r.Lease) error {
	return errors.Join(errInvalidLease, deleteInvalidLease(ctx, gateway, request, lease))
}

// Cleanup must outlive the demand that authorized creation.
func deleteInvalidLease(ctx context.Context, gateway r.Gateway, request r.Request, lease r.Lease) error {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), r.DefaultOperationTimeout)
	defer cancel()
	return gateway.Delete(cleanup, request, lease)
}
