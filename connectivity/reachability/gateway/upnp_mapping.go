package gateway

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/netip"
	"strconv"
	"time"

	r "github.com/windshare/windshare/connectivity/reachability"
)

func (u *UPnP) install(ctx context.Context, request r.Request, external netip.Addr) (r.Lease, writeOutcome, error) {
	if external.Is6() {
		lease, err := u.createPinhole(ctx, request)
		return lease, classifyWrite(err), err
	}
	port, writeErr := u.reservePort(ctx, request)
	outcome := classifyWrite(writeErr)
	if outcome != writeAccepted && (outcome != writeUncertain || port == 0) {
		return r.Lease{}, outcome, writeErr
	}
	lease := r.Lease{
		External: netip.AddrPortFrom(external, port), Lifetime: request.Lifetime,
		GatewayID: u.Service.Gateway.String(), ResourceID: fmt.Sprintf("upnp:%d:%d", request.Endpoint.Protocol, port),
		Kind: "ipv4-mapping", Token: upnpToken{},
	}
	if outcome == writeUncertain {
		u.trace(request, "upnp-write-unconfirmed", writeErr)
	}
	result, err := u.call(ctx, request, "GetSpecificPortMappingEntry", portArgs(request, port))
	if err != nil {
		// An unacknowledged write gives us no authority to delete an
		// unreadable entry. A missing entry needs no cleanup either.
		if outcome == writeAccepted && !errors.Is(err, r.ErrLeaseLost) {
			err = errors.Join(err, revokeInvalid(ctx, u, request, lease))
		}
		return r.Lease{}, outcome, errors.Join(writeErr, err)
	}
	verified, err := u.verifyMapping(ctx, request, lease, result)
	if err != nil {
		return r.Lease{}, outcome, errors.Join(writeErr, err)
	}
	return verified, outcome, nil
}

func (u *UPnP) reservePort(ctx context.Context, request r.Request) (uint16, error) {
	port := request.Endpoint.Local.Port()
	args := mappingArgs(request, port)
	if u.Service.Type == WANIPv2 {
		result, err := u.call(ctx, request, "AddAnyPortMapping", args)
		if err == nil {
			reserved, parseErr := strconv.ParseUint(result["NewReservedPort"], 10, 16)
			if parseErr != nil || reserved == 0 {
				return 0, r.ErrInvalidResponse
			}
			return uint16(reserved), nil
		}
		if classifyWrite(err) != writeUseFixedPort {
			// The suggested port need not be the one the IGD installed.
			return 0, err
		}
		u.trace(request, "upnp-add-port-fallback", err)
	}
	_, err := u.call(ctx, request, "AddPortMapping", args)
	if classifyWrite(err) != writePortConflict {
		return port, err
	}

	// An IGD may overwrite a mapping for a different listener on the
	// same host. Only a definite absence permits trying the random port.
	alternate := alternatePort(port)
	_, lookupErr := u.call(ctx, request, "GetSpecificPortMappingEntry", portArgs(request, alternate))
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}
	if errors.Is(lookupErr, errUnauthorized) {
		return 0, lookupErr
	}
	fault, ok := errors.AsType[*SOAPFault](lookupErr)
	if !ok || fault.StatusCode != http.StatusInternalServerError || fault.Code != soapNoMapping {
		u.trace(request, "upnp-alternate-port-skipped", lookupErr)
		return 0, err
	}
	u.trace(request, "upnp-port-conflict-retry", err)
	_, err = u.call(ctx, request, "AddPortMapping", mappingArgs(request, alternate))
	return alternate, err
}

func alternatePort(preferred uint16) uint16 {
	const firstDynamicPort = 49152
	const lastDynamicPort = 65535
	// Sample uniformly from the dynamic range with the occupied port removed.
	if preferred < firstDynamicPort {
		return uint16(firstDynamicPort + rand.IntN(lastDynamicPort-firstDynamicPort+1))
	}
	port := uint16(firstDynamicPort + rand.IntN(lastDynamicPort-firstDynamicPort))
	if port >= preferred {
		port++
	}
	return port
}

func (u *UPnP) verifyMapping(ctx context.Context, request r.Request, lease r.Lease, result map[string]string) (r.Lease, error) {
	// External port alone cannot identify the owner. Never revoke a rule
	// reported for a different host or a different listener on this host.
	if result["NewInternalClient"] != request.Endpoint.Local.Addr().String() ||
		result["NewInternalPort"] != strconv.Itoa(int(request.Endpoint.Local.Port())) {
		return r.Lease{}, errors.Join(r.ErrInvalidResponse, r.ErrLeaseLost)
	}
	lifetime, err := strconv.ParseUint(result["NewLeaseDuration"], 10, 32)
	if err != nil || lifetime == 0 || time.Duration(lifetime)*time.Second > request.Lifetime || result["NewEnabled"] != "1" {
		return r.Lease{}, revokeInvalid(ctx, u, request, lease)
	}
	lease.Lifetime = time.Duration(lifetime) * time.Second
	return lease, nil
}

func portArgs(request r.Request, port uint16) map[string]string {
	protocol := "UDP"
	if request.Endpoint.Protocol == r.TCP {
		protocol = "TCP"
	}
	return map[string]string{"NewRemoteHost": "", "NewExternalPort": strconv.Itoa(int(port)), "NewProtocol": protocol}
}
func mappingArgs(request r.Request, port uint16) map[string]string {
	args := portArgs(request, port)
	args["NewInternalPort"] = strconv.Itoa(int(request.Endpoint.Local.Port()))
	args["NewInternalClient"] = request.Endpoint.Local.Addr().String()
	args["NewEnabled"] = "1"
	args["NewPortMappingDescription"] = "WindShare"
	args["NewLeaseDuration"] = seconds(request.Lifetime)
	return args
}
