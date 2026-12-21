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

func (a *Auto) Create(ctx context.Context, request r.Request) r.LeaseResult {
	if err := ctx.Err(); err != nil {
		return r.Failed(err)
	}
	if request.Endpoint.Egress != a.Egress {
		return r.Failed(r.ErrUnavailable)
	}
	local := request.Endpoint.Local.Addr()
	if local.Is4() && request.Scope.Remote.IsValid() || local.Is6() && !r.PublicAddress(local) {
		return r.Failed(r.ErrUnavailable)
	}
	control := a.ControlLocal
	if !control.IsValid() {
		control = local
	}
	route := upnpRoute{generation: request.Endpoint.Generation, local: control, gateway: a.Gateway, egress: a.Egress}
	candidates, err := a.cache.open(route, local, request.Endpoint.Protocol)
	if err != nil {
		return r.Failed(err)
	}
	defer candidates.close()
	operation, cancel := context.WithTimeout(ctx, r.DefaultOperationTimeout)
	defer cancel()
	selection := a.selection(operation, candidates, request)
	plan := reservationPlan{request: request}
	result := selection.install(operation, &plan)
	result.RejectedPorts = plan.rejected
	return result
}

func (s *upnpSelection) install(operation context.Context, plan *reservationPlan) r.LeaseResult {
	request, candidates := s.request, s.candidates
	var last error
	for {
		result, err := s.next(operation)
		if err != nil {
			return r.Failed(s.failure(operation, last, err))
		}
		if result.err != nil {
			if err := operation.Err(); err != nil {
				return r.Failed(err)
			}
			last = s.rejectProbe(result)
			continue
		}
		client := result.client
		outcome, fallback := client.install(operation, plan, result.external)
		if outcome.Status == r.LeaseGranted {
			candidates.confirm(client.Service)
			outcome.Lease.Token = autoToken{service: client.Service, token: outcome.Lease.Token}
			return outcome
		}
		switch fallback {
		case skipUnreachableService:
			if operation.Err() != nil {
				return r.Failed(operation.Err())
			}
			// A failed dial after a successful probe does not invalidate
			// the confirmed service for other endpoints.
			client.trace(request, "upnp-write-not-sent", outcome.Err)
		case discardService:
			candidates.invalidateCached(client.Service)
			client.trace(request, "upnp-service-rejected", outcome.Err)
		case tryNextService:
			// A completed rollback can outlive the original operation.
			// Keep its failure diagnostic without starting another search.
			if operation.Err() != nil {
				return outcome
			}
			client.trace(request, "upnp-install-fallback", outcome.Err)
		case skipConflictingService:
			// A port conflict leaves the service usable by other endpoints.
			client.trace(request, "upnp-mapping-conflict", outcome.Err)
		default:
			return outcome
		}
		last = outcome.Err
	}
}

func (s *upnpSelection) failure(ctx context.Context, last, discovery error) error {
	if ctx.Err() != nil || last == nil {
		return cmp.Or(ctx.Err(), discovery)
	}
	// Report discovery noise separately so the selected WAN's SOAP
	// diagnostic remains available to the caller.
	if report, ok := errors.AsType[*descriptionReport](discovery); ok && report.failed > 0 && s.auto.Observe != nil {
		s.auto.Observe(r.Event{
			Kind: "upnp-description-failures", Endpoint: s.request.Endpoint, Scope: s.request.Scope,
			GatewayID: s.auto.Gateway.String(), Error: report,
		})
	}
	return last
}

func (a *Auto) Renew(ctx context.Context, request r.Request, lease r.Lease) r.LeaseResult {
	token, ok := lease.Token.(autoToken)
	if !ok {
		return r.Failed(r.ErrInvalid)
	}
	lease.Token = token.token
	renewed := (&Client{Service: token.service, HTTP: a.HTTP, Observe: a.Observe}).Renew(ctx, request, lease)
	if renewed.Status == r.LeaseGranted {
		renewed.Lease.Token = autoToken{service: token.service, token: renewed.Lease.Token}
	}
	return renewed
}

func (a *Auto) Delete(ctx context.Context, request r.Request, lease r.Lease) error {
	token, ok := lease.Token.(autoToken)
	if !ok {
		return r.ErrInvalid
	}
	lease.Token = token.token
	return (&Client{Service: token.service, HTTP: a.HTTP}).Delete(ctx, request, lease)
}
