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
	Observe  func(r.Event)
	discover upnpDiscover
	cache    upnpCache
}

func (a *Auto) client(service Service) *Client {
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
		// Preserve IPv4 metric order, including NAT-PMP and UPnP on the
		// best route before considering a lower-priority router.
		return r.Preferred
	case ip.Is6() && r.PublicAddress(ip):
		if a.Gateway.Is6() {
			return r.Alternate
		}
		if a.Gateway.Is4() && a.DiscoveryLocal.Is4() {
			return r.Compatibility
		}
	}
	return r.Inapplicable
}

func (a *Auto) Create(ctx context.Context, request r.Request) (r.Lease, error) {
	if err := ctx.Err(); err != nil {
		return r.Lease{}, err
	}
	if a.Preference(request) == r.Inapplicable {
		return r.Lease{}, r.ErrUnavailable
	}
	local := request.Endpoint.Local.Addr()
	source := a.DiscoveryLocal
	if !source.IsValid() {
		source = local
	}
	route := upnpRoute{generation: request.Endpoint.Generation, local: source, gateway: a.Gateway, egress: a.Egress}
	candidates, err := a.cache.open(route, local, request.Endpoint.Protocol)
	if err != nil {
		return r.Lease{}, err
	}
	defer candidates.close()
	operation, cancel := context.WithTimeout(ctx, r.DefaultOperationTimeout)
	defer cancel()
	selection := a.selection(operation, candidates, request)
	lease, err := selection.create(operation)
	if err != nil && selection.inboundProhibited != nil {
		// Separate WAN services may have different policies. A second
		// address for this gateway can reach the same prohibited service.
		return r.Lease{}, errors.Join(r.ErrNoFallback, selection.inboundProhibited, err)
	}
	return lease, err
}

func (s *upnpSelection) create(operation context.Context) (r.Lease, error) {
	request, candidates := s.request, s.candidates
	var last error
	for {
		result, err := s.next(operation)
		if err != nil {
			if s.probeDenial != nil {
				return r.Lease{}, errors.Join(s.probeDenial, operation.Err())
			}
			return r.Lease{}, cmp.Or(operation.Err(), last, err)
		}
		if result.err != nil {
			if err := operation.Err(); err != nil {
				return r.Lease{}, errors.Join(err, s.probeDenial, result.err)
			}
			last = s.rejectProbe(result)
			continue
		}
		client := result.client
		lease, fallback, err := client.install(operation, request, result.external)
		if err != nil {
			if stop := s.rejectInstall(operation, client, fallback, err); stop != nil {
				return r.Lease{}, stop
			}
			last = err
			continue
		}
		candidates.confirm(client.Service)
		lease.Token = autoToken{service: client.Service, token: lease.Token}
		return lease, nil
	}
}

// A nil result allows another distinct service within this discovery.
func (s *upnpSelection) rejectInstall(operation context.Context, client *Client, fallback installFallback, err error) error {
	request := s.request
	switch fallback {
	case skipUnreachableService:
		if operation.Err() != nil {
			return operation.Err()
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
			return err
		}
		client.trace(request, "upnp-install-fallback", err)
	case skipConflictingService:
		// A port conflict leaves the service usable by other endpoints.
		client.trace(request, "upnp-mapping-conflict", err)
	default:
		// A second control address may reach the very same firewall.
		// Preserve the installation decision across gateway boundaries.
		if errors.Is(err, errRequestNotSent) {
			return err
		}
		client.trace(request, "upnp-fallback-stopped", err)
		return errors.Join(r.ErrNoFallback, err)
	}
	return nil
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
