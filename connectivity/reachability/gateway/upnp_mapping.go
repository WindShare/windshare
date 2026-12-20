package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"strconv"
	"time"

	r "github.com/windshare/windshare/connectivity/reachability"
)

func (u *UPnP) install(ctx context.Context, request r.Request, external netip.Addr) (r.Lease, installFallback, error) {
	if external.Is6() {
		lease, err := u.createPinhole(ctx, request)
		return lease, fallbackForCreation(err), err
	}
	write := u.reservePort(ctx, request)
	switch classifyWrite(write.err) {
	case writeNotSent:
		return r.Lease{}, noInstallFallback, write.err
	case writeRejected:
		return r.Lease{}, fallbackForCreation(write.err), write.err
	case writeUncertain:
		u.trace(request, "upnp-write-unconfirmed", write.err)
		if write.port == 0 {
			return r.Lease{}, noInstallFallback, write.err
		}
	}
	lease := r.Lease{
		External: netip.AddrPortFrom(external, write.port), Lifetime: request.Lifetime,
		GatewayID: u.Service.Gateway.String(), ResourceID: fmt.Sprintf("upnp:%d:%d", request.Endpoint.Protocol, write.port),
		Kind: "ipv4-mapping",
	}
	verified, err := u.confirmMapping(ctx, request, lease, write)
	return verified, noInstallFallback, err
}

func (u *UPnP) renewMapping(ctx context.Context, request r.Request, lease r.Lease) (r.Lease, error) {
	write := u.addMapping(ctx, request, "AddPortMapping", lease.External.Port())
	if write.err != nil {
		// A transport failure does not invalidate an existing lease or
		// extend its original expiry. An empty ACK can still be reconciled.
		if !errors.Is(write.err, r.ErrInvalidResponse) {
			return r.Lease{}, write.err
		}
		u.trace(request, "upnp-renewal-unconfirmed", write.err)
	}
	return u.confirmMapping(ctx, request, lease, write)
}

type mappingToken struct {
	endpoint    r.Endpoint
	port        uint16
	description string
}

func ownsMapping(request r.Request, lease r.Lease) bool {
	token, ok := lease.Token.(mappingToken)
	return ok && token.description != "" && token.endpoint == request.Endpoint &&
		token.port != 0 && token.port == lease.External.Port()
}

type mappingOwnership uint8

const (
	ownershipUnknown mappingOwnership = iota
	previousWrite
	currentWrite
)

// A successful SOAP response is sufficient on IGDs that omit or rewrite
// descriptions. Without it only the exact per-write marker proves attribution.
func (w mappingWrite) ownership(previous mappingToken, entry map[string]string) mappingOwnership {
	local := w.endpoint.Local
	if entry["NewInternalClient"] != local.Addr().String() ||
		entry["NewInternalPort"] != strconv.Itoa(int(local.Port())) {
		return ownershipUnknown
	}
	switch classifyWrite(w.err) {
	case writeAccepted:
		return currentWrite
	case writeUncertain:
		description := entry["NewPortMappingDescription"]
		if description != "" && description == w.description {
			return currentWrite
		}
		if description != "" && description == previous.description {
			return previousWrite
		}
	}
	return ownershipUnknown
}

func mappingLifetime(limit time.Duration, entry map[string]string) (time.Duration, bool) {
	seconds, err := strconv.ParseUint(entry["NewLeaseDuration"], 10, 32)
	lifetime := time.Duration(seconds) * time.Second
	return lifetime, err == nil && lifetime > 0 && lifetime <= limit && entry["NewEnabled"] == "1"
}

func (u *UPnP) confirmMapping(ctx context.Context, request r.Request, lease r.Lease, write mappingWrite) (r.Lease, error) {
	previous, renewing := lease.Token.(mappingToken)
	entry, err := u.call(ctx, request, "GetSpecificPortMappingEntry", portArgs(request, write.port))
	if err != nil {
		// Only a confirmed new installation needs rollback. Keep a known
		// lease on transient read failure, and never delete an unknown rule.
		if !renewing && write.err == nil && !errors.Is(err, r.ErrLeaseLost) {
			lease.Token = write.mappingToken
			err = errors.Join(err, revokeInvalid(ctx, u, request, lease))
		}
		return r.Lease{}, errors.Join(write.err, err)
	}
	lifetime, valid := mappingLifetime(request.Lifetime, entry)
	switch write.ownership(previous, entry) {
	case currentWrite:
		lease.Token = write.mappingToken
		if !valid {
			return r.Lease{}, errors.Join(write.err, revokeInvalid(ctx, u, request, lease))
		}
		lease.Lifetime = lifetime
		return lease, nil
	case previousWrite:
		// The old lease remains usable only until its original expiry.
		if valid {
			return r.Lease{}, write.err
		}
	}
	// Losing authority to publish or renew a mapping does not confer
	// authority to remove it, even if the IGD reports a permanent lease.
	err = write.err
	if !errors.Is(err, r.ErrInvalidResponse) {
		err = errors.Join(err, r.ErrInvalidResponse)
	}
	u.trace(request, "upnp-mapping-ownership-unconfirmed", err)
	if renewing {
		err = errors.Join(err, r.ErrLeaseLost)
	}
	return r.Lease{}, err
}
