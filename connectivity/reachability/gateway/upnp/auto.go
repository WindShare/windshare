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
	Gateway netip.Addr
	Egress  string
	// DiscoveryLocal sets the local source address for SSDP discovery and
	// description fetches. When set, it must match the gateway family; when
	// unset, it falls back to the request endpoint's local address (valid only
	// for IPv4, since IPv6 requests carry a GUA). For IPv6 gateways, both
	// Gateway and DiscoveryLocal must be link-local unicast addresses whose
	// zone matches the positive interface index in Egress; otherwise Auto is
	// inapplicable and Create returns reachability.ErrUnavailable.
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

var _ r.Selector = (*Auto)(nil)

func (a *Auto) trace(req r.Request, kind string, cause error) {
	if a.Observe != nil {
		a.Observe(r.Event{Kind: kind, Endpoint: req.Endpoint, Scope: req.Scope, GatewayID: a.Gateway.String(), Error: cause})
	}
}

func (a *Auto) client(service Service) *Client {
	return &Client{Service: service, HTTP: a.HTTP, Observe: a.Observe}
}

func (a *Auto) discoverFunc() upnpDiscover {
	if a.discover != nil {
		return a.discover
	}
	observe := a.Observe
	return func(ctx context.Context, route upnpRoute, publish func([]Service) bool) error {
		return discoverUPnP(ctx, route, publish, observe)
	}
}

type autoToken struct {
	service Service
	token   any
}

func (a *Auto) Applicable(request r.Request) bool {
	if request.Endpoint.Egress != a.Egress {
		return false
	}
	ip := request.Endpoint.Local.Addr()
	if ip.Is4() {
		return a.Gateway.Is4() && (!a.DiscoveryLocal.IsValid() || a.DiscoveryLocal.Is4()) && !request.Scope.Remote.IsValid()
	}
	if !ip.Is6() || !r.PublicAddress(ip) {
		return false
	}
	_, ok := ipv6DiscoveryInterface(a.Egress, a.DiscoveryLocal, a.Gateway)
	return ok
}

func (a *Auto) routeFor(request r.Request) upnpRoute {
	source := a.DiscoveryLocal
	if !source.IsValid() {
		source = request.Endpoint.Local.Addr()
	}
	return upnpRoute{generation: request.Endpoint.Generation, local: source, gateway: a.Gateway, egress: a.Egress}
}

type createOutcome uint8

const (
	createOutcomeNone createOutcome = iota
	createOutcomeTerminal
	createOutcomeCooldown
)

func (a *Auto) Create(ctx context.Context, request r.Request) (r.Lease, error) {
	if err := ctx.Err(); err != nil {
		return r.Lease{}, err
	}
	if !a.Applicable(request) {
		return r.Lease{}, r.ErrUnavailable
	}
	local := request.Endpoint.Local.Addr()
	route := a.routeFor(request)
	if a.cache.isTerminal(route, request) {
		a.trace(request, "upnp-terminal-skipped", r.ErrUnavailable)
		return r.Lease{}, r.ErrUnavailable
	}
	candidates, err := a.cache.open(route, local, request.Endpoint.Protocol)
	if err != nil {
		if errors.Is(err, errRouteCooldown) {
			a.trace(request, "upnp-route-cooldown-skipped", err)
		}
		return r.Lease{}, err
	}
	defer candidates.close()
	operation, cancel := context.WithTimeout(ctx, r.DefaultOperationTimeout)
	defer cancel()
	selection := a.selection(operation, candidates, request)
	lease, outcome, err := selection.create(operation)
	if err != nil {
		switch outcome {
		case createOutcomeTerminal:
			a.cache.markTerminal(route, request)
		case createOutcomeCooldown:
			a.cache.markCooldown(route, err)
		}
	}
	return lease, err
}

func (s *upnpSelection) create(operation context.Context) (r.Lease, createOutcome, error) {
	request, candidates := s.request, s.candidates
	var last error
	for {
		result, err := s.next(operation)
		if err != nil {
			return r.Lease{}, createOutcomeNone, cmp.Or(operation.Err(), last, err)
		}
		if result.err != nil {
			if err := operation.Err(); err != nil {
				return r.Lease{}, createOutcomeNone, err
			}
			if isFirewallPolicyStop(result.err) {
				// Deterministic router policy replies (FirewallEnabled=0 or
				// InboundPinholeAllowed=0) settle this route without waiting
				// out the rest of ssdpWindow or probing other WAN services.
				return r.Lease{}, createOutcomeCooldown, result.err
			}
			last = s.rejectProbe(result)
			continue
		}
		client := result.client
		lease, fallback, err := client.install(operation, request, result.external)
		if err != nil {
			if outcome, stop := s.rejectInstall(operation, client, fallback, err); stop != nil {
				return r.Lease{}, outcome, stop
			}
			last = err
			continue
		}
		candidates.confirm(client.Service)
		lease.Token = autoToken{service: client.Service, token: lease.Token}
		return lease, createOutcomeNone, nil
	}
}

// A nil stop error allows another distinct service within this discovery.
func (s *upnpSelection) rejectInstall(operation context.Context, client *Client, fallback installFallback, err error) (createOutcome, error) {
	request := s.request
	switch fallback {
	case skipUnreachableService:
		if operation.Err() != nil {
			return createOutcomeNone, operation.Err()
		}
		// A failed dial after a successful probe does not invalidate
		// the confirmed service for other endpoints.
		client.trace(request, "upnp-write-not-sent", err)
	case discardService:
		s.candidates.invalidateCached(client.Service)
		client.trace(request, "upnp-service-rejected", err)
	case tryNextService:
		// A completed rollback can outlive the original operation.
		// Keep its failure diagnostic without starting another search.
		if operation.Err() != nil {
			return createOutcomeNone, err
		}
		client.trace(request, "upnp-install-fallback", err)
	case skipConflictingService:
		// A port conflict leaves the service usable by other endpoints.
		client.trace(request, "upnp-mapping-conflict", err)
	case stopOperation:
		return createOutcomeNone, err
	case stopCooldown:
		// Align AddPinhole 702/703 with GetFirewallStatus policy stops: abort
		// remaining discovery and cool down the route instead of marking terminal.
		if errors.Is(err, errFirewallDisabled) {
			client.trace(request, "upnp-firewall-disabled", err)
		} else {
			client.trace(request, "upnp-pinhole-prohibited", err)
		}
		return createOutcomeCooldown, err
	default:
		// Preserve an unsafe or unauthorized installation decision across
		// catalog refreshes for this router.
		client.trace(request, "upnp-fallback-stopped", err)
		return createOutcomeTerminal, err
	}
	return createOutcomeNone, nil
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
