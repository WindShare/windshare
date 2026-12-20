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
	case writeNotSent, writeRejected:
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
	return u.confirmMapping(ctx, request, lease, write)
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
	verified, _, err := u.confirmMapping(ctx, request, lease, write)
	return verified, err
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

type mappingTarget uint8

const (
	targetIncomplete mappingTarget = iota
	targetConflict
	targetMatch
)

func compareMappingTarget(local netip.AddrPort, entry map[string]string) mappingTarget {
	client, port := entry["NewInternalClient"], entry["NewInternalPort"]
	// A missing field must not hide a contradiction in the other field.
	if (client != "" && client != local.Addr().String()) ||
		(port != "" && port != strconv.Itoa(int(local.Port()))) {
		return targetConflict
	}
	if client == "" || port == "" {
		return targetIncomplete
	}
	return targetMatch
}

func (target mappingTarget) usableLifetime(limit time.Duration, entry map[string]string) (time.Duration, bool) {
	if target != targetMatch || entry["NewEnabled"] != "1" {
		return 0, false
	}
	seconds, err := strconv.ParseUint(entry["NewLeaseDuration"], 10, 32)
	lifetime := time.Duration(seconds) * time.Second
	return lifetime, err == nil && lifetime > 0 && lifetime <= limit
}

type mappingDecision uint8

const (
	rejectMapping mappingDecision = iota
	retainPreviousLease
	revokeInvalidMapping
	publishMapping
)

func (w mappingWrite) assess(previous mappingToken, limit time.Duration, entry map[string]string) (mappingDecision, time.Duration) {
	target := compareMappingTarget(w.endpoint.Local, entry)
	if target == targetConflict {
		return rejectMapping, 0
	}
	description := entry["NewPortMappingDescription"]
	currentMarker := description != "" && description == w.description
	confirmedTarget := w.err == nil && target == targetMatch
	if lifetime, valid := target.usableLifetime(limit, entry); valid {
		// Some IGDs omit or rewrite descriptions on successful writes.
		if confirmedTarget || currentMarker {
			return publishMapping, lifetime
		}
		if description != "" && description == previous.description {
			return retainPreviousLease, 0
		}
		return rejectMapping, 0
	}
	// DeletePortMapping cannot check a marker. Only this write's marker
	// can fill gaps in the target, and a different description vetoes rollback.
	if currentMarker || (confirmedTarget && description == "") {
		return revokeInvalidMapping, 0
	}
	return rejectMapping, 0
}

func (u *UPnP) confirmMapping(ctx context.Context, request r.Request, lease r.Lease, write mappingWrite) (r.Lease, installFallback, error) {
	previous, renewing := lease.Token.(mappingToken)
	// A read can race an unacknowledged write. Even a matching marker
	// authorizes reconciliation only, never installation on a second WAN.
	acknowledgedCreate := !renewing && write.err == nil
	entry, err := u.call(ctx, request, "GetSpecificPortMappingEntry", portArgs(request, write.port))
	if err != nil {
		if acknowledgedCreate && confirmsMappingAbsent(err) {
			return r.Lease{}, tryNextService, err
		}
		// An unreadable entry permits best-effort rollback of an acknowledged
		// create, but supplies no evidence that the mapping was invalid.
		if acknowledgedCreate && !errors.Is(err, r.ErrLeaseLost) {
			lease.Token = write.mappingToken
			err = errors.Join(err, revokeInvalid(ctx, u, request, lease))
		}
		return r.Lease{}, noInstallFallback, errors.Join(write.err, err)
	}
	decision, lifetime := write.assess(previous, request.Lifetime, entry)
	switch decision {
	case publishMapping:
		lease.Token = write.mappingToken
		lease.Lifetime = lifetime
		return lease, noInstallFallback, nil
	case revokeInvalidMapping:
		lease.Token = write.mappingToken
		u.trace(request, "upnp-invalid-mapping-rollback", r.ErrInvalidResponse)
		deleteErr := deleteInvalidLease(ctx, u, request, lease)
		if acknowledgedCreate && deleteErr == nil {
			return r.Lease{}, tryNextService, errInvalidLease
		}
		return r.Lease{}, noInstallFallback, errors.Join(write.err, errInvalidLease, deleteErr)
	case retainPreviousLease:
		// The old lease remains usable only until its original expiry.
		return r.Lease{}, noInstallFallback, write.err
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
	return r.Lease{}, noInstallFallback, err
}
