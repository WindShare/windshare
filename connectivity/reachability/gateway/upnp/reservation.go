package upnp

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	randv2 "math/rand/v2"
	"net/http"
	"slices"
	"strconv"

	r "github.com/windshare/windshare/connectivity/reachability"
)

type installFallback uint8

const (
	stopUnsafe installFallback = iota
	stopOperation
	stopCooldown
	tryNextService
	skipConflictingService
	skipUnreachableService
	discardService
)

// A failed creation alone permits another write only if it was unsent or
// explicitly rejected. Accepted mappings need separate readback evidence.
func fallbackForCreation(err error) installFallback {
	if err == nil || errors.Is(err, errUnauthorized) {
		return stopUnsafe
	}
	if errors.Is(err, errRequestNotSent) {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return stopOperation
		}
		return skipUnreachableService
	}
	if errors.Is(err, errPortExcluded) {
		return skipConflictingService
	}
	if errors.Is(err, context.Canceled) {
		// A request canceled after being sent on the wire has an uncertain outcome.
		return stopUnsafe
	}
	if errors.Is(err, errControlUnsupported) {
		return discardService
	}
	f, ok := errors.AsType[*SOAPFault](err)
	if !ok || f.StatusCode != http.StatusInternalServerError {
		return stopUnsafe
	}
	switch f.Action {
	case "AddAnyPortMapping":
		switch f.Code {
		case soapSamePortOnly, soapPermanentOnly, soapExternalWildcardOnly, soapNoPorts:
			return discardService
		default:
			return tryNextService
		}
	case "AddPortMapping":
		switch f.Code {
		case soapConflict:
			return skipConflictingService
		case soapInvalidAction, soapOptionalActionNotImplemented,
			soapSamePortOnly, soapPermanentOnly, soapExternalWildcardOnly, soapNoPorts:
			return discardService
		default:
			return tryNextService
		}
	case "AddPinhole":
		switch f.Code {
		case soapFirewallDisabled, soapInboundPinholeNotAllowed:
			return stopCooldown
		case soapInvalidAction, soapOptionalActionNotImplemented:
			return discardService
		default:
			return tryNextService
		}
	default:
		return stopUnsafe
	}
}

func shouldFallbackToFixedPort(err error) bool {
	f, ok := errors.AsType[*SOAPFault](err)
	if !ok || f.StatusCode != http.StatusInternalServerError || f.Action != "AddAnyPortMapping" {
		return false
	}
	switch f.Code {
	// Consumer IGDv2 routers commonly report generic 501 Action Failed for
	// stubbed or broken AddAnyPortMapping while AddPortMapping still works.
	// HTTP 500 SOAP 501 is already an explicit rejection with no side
	// effect, so try same-service AddPortMapping before skipping the WAN.
	case soapInvalidAction, soapActionFailed, soapOptionalActionNotImplemented:
		return true
	default:
		return false
	}
}

func isPortConflictFault(err error) bool {
	f, ok := errors.AsType[*SOAPFault](err)
	return ok && f.StatusCode == http.StatusInternalServerError &&
		f.Action == "AddPortMapping" && f.Code == soapConflict
}

type mappingWrite struct {
	mappingToken
	err error
}

func (u *Client) addMapping(ctx context.Context, request r.Request, action string, port uint16) mappingWrite {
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
		endpoint:     request.Endpoint,
		port:         port,
		issuedMarker: args["NewPortMappingDescription"],
		err:          err,
	}
}

// Selection is serial across WANs. Each occupied port belongs to the
// operation even when a later write succeeds, times out, or is canceled.
type reservationPlan struct {
	request  r.Request
	rejected []r.PortRejection
}

var errPortExcluded = fmt.Errorf("%w: UPnP external port previously rejected", r.ErrUnavailable)

func (u *Client) rejectedPort(request r.Request, port uint16) r.PortRejection {
	return r.PortRejection{
		ServicePort: r.ServicePort{ServiceID: u.Service.URL, ExternalPort: port},
		CheckAbsent: u.checkVacancy(request, port),
	}
}

func (p *reservationPlan) reject(u *Client, port uint16) {
	if len(p.rejected) == 0 {
		// The caller can reuse its snapshot for concurrent operations.
		p.request.ExcludedPorts = slices.Clip(p.request.ExcludedPorts)
	}
	rejected := u.rejectedPort(p.request, port)
	p.rejected = append(p.rejected, rejected)
	p.request.ExcludedPorts = append(p.request.ExcludedPorts, rejected.ServicePort)
}

// AddAnyPortMapping accepts a suggestion but cannot exclude ports. A fixed
// request still lets this WAN map the listener when its preferred port is free.
func (s Service) canUseAddAny(request r.Request) bool {
	return s.Type == WANIPv2 && !slices.ContainsFunc(request.ExcludedPorts, func(port r.ServicePort) bool {
		return port.AppliesTo(s.URL)
	})
}

func (u *Client) reservePort(ctx context.Context, plan *reservationPlan) (mappingWrite, writeOutcome) {
	request := plan.request
	port := request.Endpoint.Local.Port()
	if request.PortExcluded(u.Service.URL, port) {
		return u.reserveAlternate(ctx, plan, errPortExcluded)
	}
	if u.Service.canUseAddAny(request) {
		write := u.addMapping(ctx, request, "AddAnyPortMapping", port)
		if !shouldFallbackToFixedPort(write.err) {
			return write, classifyWrite(write.err)
		}
		u.trace(request, "upnp-add-port-fallback", write.err)
	}
	write := u.addMapping(ctx, request, "AddPortMapping", port)
	if !isPortConflictFault(write.err) {
		return write, classifyWrite(write.err)
	}

	plan.reject(u, port)
	return u.reserveAlternate(ctx, plan, write.err)
}

func (u *Client) reserveAlternate(ctx context.Context, plan *reservationPlan, conflict error) (mappingWrite, writeOutcome) {
	// An IGD may overwrite a mapping for a different listener on the
	// same host. Only a definite absence permits trying the random port.
	request := plan.request
	alternate := alternatePort(request, u.Service.URL)
	if alternate == 0 {
		return mappingWrite{err: conflict}, writeRejected
	}
	_, lookupErr := u.call(ctx, request, "GetSpecificPortMappingEntry", portArgs(request, alternate))
	if lookupErr == nil {
		// Another listener may later prefer this port, even if this demand just ended.
		plan.reject(u, alternate)
	}
	if ctx.Err() != nil {
		// The vacancy probe was interrupted before any alternate write was sent.
		return mappingWrite{err: ctx.Err()}, writeNotSent
	}
	if errors.Is(lookupErr, errUnauthorized) {
		return mappingWrite{err: lookupErr}, writeNotSent
	}
	if !confirmsMappingAbsent(lookupErr) {
		u.trace(request, "upnp-alternate-port-skipped", lookupErr)
		return mappingWrite{err: conflict}, writeRejected
	}
	u.trace(request, "upnp-port-conflict-retry", conflict)
	write := u.addMapping(ctx, request, "AddPortMapping", alternate)
	if isPortConflictFault(write.err) {
		plan.reject(u, alternate)
	}
	return write, classifyWrite(write.err)
}

func alternatePort(request r.Request, serviceID string) uint16 {
	const firstDynamicPort = 49152
	const dynamicPorts = 65536 - firstDynamicPort
	// Sample uniformly from the remaining range. Only one candidate gets
	// a network probe, regardless of how many ports were rejected.
	var excluded []uint16
	for _, entry := range request.ExcludedPorts {
		if entry.AppliesTo(serviceID) && entry.ExternalPort >= firstDynamicPort {
			excluded = append(excluded, entry.ExternalPort)
		}
	}
	slices.Sort(excluded)
	excluded = slices.Compact(excluded)
	if len(excluded) == dynamicPorts {
		return 0
	}
	port := uint16(firstDynamicPort + randv2.IntN(dynamicPorts-len(excluded)))
	for _, blocked := range excluded {
		if port < blocked {
			break
		}
		port++
	}
	return port
}

// Keep the description within 15 bytes so 16-byte C buffers (including NUL) on
// older IGDs do not truncate it, while keeping a recognizable WindShare prefix.
// Five base32 characters (25-bit entropy) still distinguish a fresh write from
// prior leases when reconciling an unconfirmed reply.
const (
	mappingDescriptionPrefix = "WindShare-"
	mappingIDLength          = 5
)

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
	args["NewPortMappingDescription"] = mappingDescriptionPrefix + rand.Text()[:mappingIDLength]
	args["NewLeaseDuration"] = seconds(request.Lifetime)
	return args
}
