package upnp

import (
	"cmp"
	"context"
	"errors"
	"net/netip"

	r "github.com/windshare/windshare/connectivity/reachability"
)

// Auto discovers and caches UPnP IGD services for one default gateway while
// supporting concurrent Create/Renew/Delete calls across independent resources.
type Auto struct {
	Gateway        netip.Addr
	Egress         string
	DiscoveryLocal netip.Addr
	HTTP           HTTPDo
	// Observe may be invoked concurrently across independent resources and
	// gateways (and alongside reachability.Authority.Observe when shared).
	// Callers must supply a concurrency-safe, non-blocking callback that does
	// not reenter Authority.
	Observe     func(r.Event)
	compat      *Auto
	compatOwner *Auto
	discover    upnpDiscover
	cache       upnpCache
}

// AttachIPv4Compat binds a same-egress IPv4 Auto as the cross-family IPv6
// firewall fallback. Once paired, the IPv4 Auto stops advertising standalone
// IPv6 compatibility so native IPv6 policy denials and uncertain writes stay
// enclosed within UPnP without blocking unrelated protocols like DHCP PCP.
func (a *Auto) AttachIPv4Compat(compat *Auto) {
	if a == nil || compat == nil || a.compat != nil || compat.compatOwner != nil ||
		!a.Gateway.Is6() || !compat.Gateway.Is4() || a.Egress != compat.Egress {
		return
	}
	a.compat = compat
	compat.compatOwner = a
}

func (a *Auto) client(service Service) *Client {
	if service.Gateway.Is4() && a.compat != nil {
		return a.compat.client(service)
	}
	return &Client{Service: service, compatIPv4: a.DiscoveryLocal, HTTP: a.HTTP, Observe: a.Observe}
}

type autoToken struct {
	service Service
	token   any
}

func (a *Auto) Preference(request r.Request) r.Preference {
	if request.Endpoint.Egress != a.Egress {
		return r.Inapplicable
	}
	ip := request.Endpoint.Local.Addr()
	switch {
	case ip.Is4() && a.Gateway.Is4() && !request.Scope.Remote.IsValid():
		// Preserve route metric order across PCP, NAT-PMP, and UPnP.
		return r.Preferred
	case ip.Is6() && r.PublicAddress(ip):
		if a.Gateway.Is6() {
			return r.Preferred
		}
		if a.Gateway.Is4() && a.DiscoveryLocal.Is4() && a.compatOwner == nil {
			return r.Compatibility
		}
	}
	return r.Inapplicable
}

func (a *Auto) routeFor(request r.Request) upnpRoute {
	source := a.DiscoveryLocal
	if !source.IsValid() {
		source = request.Endpoint.Local.Addr()
	}
	return upnpRoute{generation: request.Endpoint.Generation, local: source, gateway: a.Gateway, egress: a.Egress}
}

func (a *Auto) Create(ctx context.Context, request r.Request) (r.Lease, error) {
	if err := ctx.Err(); err != nil {
		return r.Lease{}, err
	}
	if a.Preference(request) == r.Inapplicable {
		return r.Lease{}, r.ErrUnavailable
	}
	lease, terminal, err := a.createSingle(ctx, request)
	if err == nil {
		return lease, nil
	}
	if terminal || a.compat == nil || !request.Endpoint.Local.Addr().Is6() || ctx.Err() != nil {
		return r.Lease{}, err
	}
	compatLease, _, compatErr := a.compat.createSingle(ctx, request)
	if compatErr != nil {
		return r.Lease{}, compatErr
	}
	return compatLease, nil
}

func (a *Auto) createSingle(ctx context.Context, request r.Request) (r.Lease, bool, error) {
	if err := ctx.Err(); err != nil {
		return r.Lease{}, false, err
	}
	local := request.Endpoint.Local.Addr()
	route := a.routeFor(request)
	if a.cache.isTerminal(route, request) {
		return r.Lease{}, true, r.ErrUnavailable
	}
	candidates, err := a.cache.open(route, local, request.Endpoint.Protocol)
	if err != nil {
		return r.Lease{}, false, err
	}
	defer candidates.close()
	operation, cancel := context.WithTimeout(ctx, r.DefaultOperationTimeout)
	defer cancel()
	selection := a.selection(operation, candidates, request)
	lease, terminal, err := selection.create(operation)
	if err != nil && terminal {
		a.cache.markTerminal(route, request)
	}
	return lease, terminal, err
}

func (s *upnpSelection) create(operation context.Context) (r.Lease, bool, error) {
	request, candidates := s.request, s.candidates
	var last error
	for {
		result, err := s.next(operation)
		if err != nil {
			if s.probeDenial != nil {
				return r.Lease{}, true, errors.Join(s.probeDenial, operation.Err())
			}
			if s.inboundProhibited != nil {
				return r.Lease{}, true, errors.Join(s.inboundProhibited, cmp.Or(operation.Err(), last, err))
			}
			return r.Lease{}, false, cmp.Or(operation.Err(), last, err)
		}
		if result.err != nil {
			if err := operation.Err(); err != nil {
				denied := s.probeDenial != nil || errors.Is(result.err, errUnauthorized)
				prohibited := (s.inboundProhibited != nil || errors.Is(result.err, errInboundPinholeProhibited)) &&
					!errors.Is(err, context.Canceled)
				return r.Lease{}, denied || prohibited, errors.Join(err, s.probeDenial, s.inboundProhibited, result.err)
			}
			last = s.rejectProbe(result)
			continue
		}
		client := result.client
		lease, fallback, err := client.install(operation, request, result.external)
		if err != nil {
			if terminal, stop := s.rejectInstall(operation, client, fallback, err); stop != nil {
				if !terminal && s.inboundProhibited != nil && !errors.Is(stop, context.Canceled) {
					return r.Lease{}, true, errors.Join(s.inboundProhibited, stop)
				}
				return r.Lease{}, terminal, stop
			}
			last = err
			continue
		}
		candidates.confirm(client.Service)
		lease.Token = autoToken{service: client.Service, token: lease.Token}
		return lease, false, nil
	}
}

// A nil stop error allows another distinct service within this discovery.
func (s *upnpSelection) rejectInstall(operation context.Context, client *Client, fallback installFallback, err error) (terminal bool, stop error) {
	request := s.request
	switch fallback {
	case skipUnreachableService:
		if operation.Err() != nil {
			return false, operation.Err()
		}
		// A failed dial after a successful probe does not invalidate
		// the confirmed service for other endpoints.
		client.trace(request, "upnp-write-not-sent", err)
	case discardService:
		s.candidates.invalidateCached(client.Service)
		client.trace(request, "upnp-service-rejected", err)
	case tryNextService:
		if fault, ok := errors.AsType[*SOAPFault](err); ok && fault.Action == "AddPinhole" && fault.Code == soapInboundProhibited {
			s.inboundProhibited = fault
		}
		// A completed rollback can outlive the original operation.
		// Keep its failure diagnostic without starting another search.
		if operation.Err() != nil {
			return false, err
		}
		client.trace(request, "upnp-install-fallback", err)
	case skipConflictingService:
		// A port conflict leaves the service usable by other endpoints.
		client.trace(request, "upnp-mapping-conflict", err)
	case stopOperation:
		return false, err
	default:
		// Preserve an unsafe or unauthorized installation decision across
		// compatibility control addresses and catalog refreshes for this router.
		client.trace(request, "upnp-fallback-stopped", err)
		return true, err
	}
	return false, nil
}

func (a *Auto) Renew(ctx context.Context, request r.Request, lease r.Lease) (r.Lease, error) {
	token, ok := lease.Token.(autoToken)
	if !ok {
		return r.Lease{}, r.ErrInvalid
	}
	lease.Token = token.token
	renewed, err := a.client(token.service).Renew(ctx, request, lease)
	if err == nil {
		renewed.Token = autoToken{service: token.service, token: renewed.Token}
	}
	return renewed, err
}

func (a *Auto) Delete(ctx context.Context, request r.Request, lease r.Lease) error {
	token, ok := lease.Token.(autoToken)
	if !ok {
		return r.ErrInvalid
	}
	lease.Token = token.token
	return a.client(token.service).Delete(ctx, request, lease)
}
