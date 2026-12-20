package gateway

import (
	"context"
	"crypto/rand"
	"errors"
	randv2 "math/rand/v2"
	"net/http"
	"strconv"

	r "github.com/windshare/windshare/connectivity/reachability"
)

type installFallback uint8

const (
	noInstallFallback installFallback = iota
	tryFixedPort
	retryPortConflict
	tryNextService
)

// Interpret only the original installation fault. A read-back or cleanup
// failure with the same SOAP code cannot authorize another write.
func fallbackForWrite(err error) installFallback {
	f, ok := errors.AsType[*SOAPFault](err)
	if !ok {
		return noInstallFallback
	}
	switch f.Action {
	case "AddPortMapping":
		switch f.Code {
		case soapConflict:
			return retryPortConflict
		case soapInvalidAction, soapSamePortOnly, soapPermanentOnly, soapNoPorts:
			return tryNextService
		}
	case "AddAnyPortMapping":
		switch f.Code {
		case soapInvalidAction:
			return tryFixedPort
		case soapNoPorts:
			return tryNextService
		}
	case "AddPinhole":
		if f.Code == soapInvalidAction {
			return tryNextService
		}
	}
	return noInstallFallback
}

type mappingWrite struct {
	mappingToken
	err error
}

func (u *UPnP) addMapping(ctx context.Context, request r.Request, action string, port uint16) mappingWrite {
	args := mappingArgs(request, port)
	result, err := u.call(ctx, request, action, args)
	if action == "AddAnyPortMapping" {
		// The suggested port need not be the one installed. No lookup
		// against that port is meaningful if the reservation reply was lost.
		if err != nil {
			return mappingWrite{err: err}
		}
		reserved, parseErr := strconv.ParseUint(result["NewReservedPort"], 10, 16)
		if parseErr != nil || reserved == 0 {
			return mappingWrite{err: r.ErrInvalidResponse}
		}
		port = uint16(reserved)
	}
	return mappingWrite{
		mappingToken: mappingToken{endpoint: request.Endpoint, port: port, description: args["NewPortMappingDescription"]},
		err:          err,
	}
}

func (u *UPnP) reservePort(ctx context.Context, request r.Request) mappingWrite {
	port := request.Endpoint.Local.Port()
	if u.Service.Type == WANIPv2 {
		write := u.addMapping(ctx, request, "AddAnyPortMapping", port)
		if fallbackForWrite(write.err) != tryFixedPort {
			return write
		}
		u.trace(request, "upnp-add-port-fallback", write.err)
	}
	write := u.addMapping(ctx, request, "AddPortMapping", port)
	if fallbackForWrite(write.err) != retryPortConflict {
		return write
	}

	// An IGD may overwrite a mapping for a different listener on the
	// same host. Only a definite absence permits trying the random port.
	alternate := alternatePort(port)
	_, lookupErr := u.call(ctx, request, "GetSpecificPortMappingEntry", portArgs(request, alternate))
	if ctx.Err() != nil {
		return mappingWrite{err: errors.Join(errRequestNotSent, ctx.Err())}
	}
	if errors.Is(lookupErr, errUnauthorized) {
		return mappingWrite{err: lookupErr}
	}
	fault, ok := errors.AsType[*SOAPFault](lookupErr)
	if !ok || fault.StatusCode != http.StatusInternalServerError || fault.Code != soapNoMapping {
		u.trace(request, "upnp-alternate-port-skipped", lookupErr)
		return write
	}
	u.trace(request, "upnp-port-conflict-retry", write.err)
	return u.addMapping(ctx, request, "AddPortMapping", alternate)
}

func alternatePort(preferred uint16) uint16 {
	const firstDynamicPort = 49152
	const lastDynamicPort = 65535
	// Sample uniformly from the dynamic range with the occupied port removed.
	if preferred < firstDynamicPort {
		return uint16(firstDynamicPort + randv2.IntN(lastDynamicPort-firstDynamicPort+1))
	}
	port := uint16(firstDynamicPort + randv2.IntN(lastDynamicPort-firstDynamicPort))
	if port >= preferred {
		port++
	}
	return port
}

// Keep the description short for older IGDs. A fresh identifier on every
// write prevents a previous lease from confirming a lost renewal.
const mappingIDLength = 16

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
	args["NewPortMappingDescription"] = "WindShare-" + rand.Text()[:mappingIDLength]
	args["NewLeaseDuration"] = seconds(request.Lifetime)
	return args
}
