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
	Gateway      netip.Addr
	Egress       string
	ControlLocal netip.Addr
	HTTP         HTTPDo
	// Observe may be invoked concurrently across independent resources and
	// gateways (and alongside reachability.Authority.Observe when shared).
	// Callers must supply a concurrency-safe, non-blocking callback that does
	// not reenter Authority.
	Observe  func(r.Event)
	discover upnpDiscover
	cache    upnpCache
}

type autoToken struct {
	service Service
	token   any
}

func (a *Auto) CreationRouter() netip.Addr { return a.Gateway }

func (a *Auto) Create(ctx context.Context, request r.Request) (r.Lease, error) {
	if err := ctx.Err(); err != nil {
		return r.Lease{}, err
	}
	if request.Endpoint.Egress != a.Egress {
		return r.Lease{}, r.ErrUnavailable
	}
	local := request.Endpoint.Local.Addr()
	if local.Is4() && request.Scope.Remote.IsValid() || local.Is6() && !r.PublicAddress(local) {
		return r.Lease{}, r.ErrUnavailable
	}
	control := a.ControlLocal
	if !control.IsValid() {
		control = local
	}
	route := upnpRoute{generation: request.Endpoint.Generation, local: control, gateway: a.Gateway, egress: a.Egress}
	candidates, err := a.cache.open(route, local, request.Endpoint.Protocol)
	if err != nil {
		return r.Lease{}, err
	}
	defer candidates.close()
	operation, cancel := context.WithTimeout(ctx, r.DefaultOperationTimeout)
	defer cancel()
	selection := a.selection(operation, candidates, request)
	var last error
	for {
		result, err := selection.next(operation)
		if err != nil {
			return r.Lease{}, selection.failure(operation, last, err)
		}
		if result.err != nil {
			if err := operation.Err(); err != nil {
				return r.Lease{}, err
			}
			last = selection.rejectProbe(result)
			continue
		}
		client := result.client
		lease, fallback, err := client.install(operation, request, result.external)
		if err != nil {
			switch fallback {
			case skipUnreachableService:
				if operation.Err() != nil {
					return r.Lease{}, operation.Err()
				}
				// A failed dial after a successful probe does not invalidate
				// the confirmed service for other endpoints.
				client.trace(request, "upnp-write-not-sent", err)
			case discardService:
				candidates.invalidateCached(client.Service)
				client.trace(request, "upnp-service-rejected", err)
			case tryNextService:
				// A completed rollback can outlive the original operation.
				// Keep its failure diagnostic without starting another search.
				if operation.Err() != nil {
					return r.Lease{}, err
				}
				client.trace(request, "upnp-install-fallback", err)
			case skipConflictingService:
				// A port conflict leaves the service usable by other endpoints.
				client.trace(request, "upnp-mapping-conflict", err)
			default:
				return r.Lease{}, err
			}
			last = err
			continue
		}
		candidates.confirm(client.Service)
		lease.Token = autoToken{service: client.Service, token: lease.Token}
		return lease, nil
	}
}

func (s *upnpSelection) failure(ctx context.Context, last, discovery error) error {
	if ctx.Err() != nil || last == nil {
		return cmp.Or(ctx.Err(), discovery)
	}
	// Unrelated HTTP failures help diagnose discovery, but must not
	// change how the authority classifies a SOAP failure.
	if report, ok := errors.AsType[*descriptionReport](discovery); ok && report.failed > 0 && s.auto.Observe != nil {
		s.auto.Observe(r.Event{
			Kind: "upnp-description-failures", Endpoint: s.request.Endpoint, Scope: s.request.Scope,
			GatewayID: s.auto.Gateway.String(), Error: report,
		})
	}
	return last
}

func (a *Auto) Renew(ctx context.Context, request r.Request, lease r.Lease) (r.Lease, error) {
	token, ok := lease.Token.(autoToken)
	if !ok {
		return r.Lease{}, r.ErrInvalid
	}
	lease.Token = token.token
	renewed, err := (&Client{Service: token.service, HTTP: a.HTTP, Observe: a.Observe}).Renew(ctx, request, lease)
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
	return (&Client{Service: token.service, HTTP: a.HTTP}).Delete(ctx, request, lease)
}
