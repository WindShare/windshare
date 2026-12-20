package gateway

import (
	"bytes"
	"cmp"
	"context"
	"encoding/xml"
	"errors"
	"io"
	"net/netip"
	"net/url"
	"strconv"
	"strings"

	"github.com/windshare/windshare/connectivity/networkstate"
	r "github.com/windshare/windshare/connectivity/reachability"
)

const maxServices = 8

func EgressID(index int) string { return strconv.Itoa(index) }

// Defaults uses only OS-reported default routers. DHCP/configured PCP groups
// can replace this fallback using DiscoverPCP; nothing scans guessed subnets.
func Defaults(snapshot networkstate.Snapshot, observe func(r.Event)) []r.Gateway {
	var gateways []r.Gateway
	for _, route := range snapshot.Routes() {
		if !route.Gateway.IsValid() || route.Gateway.IsUnspecified() {
			continue
		}
		egress := EgressID(route.InterfaceIndex)
		server := netip.AddrPortFrom(route.Gateway, controlPort)
		gateways = append(gateways, &PCP{Server: server, Egress: egress})
		if route.Gateway.Is4() {
			var controlLocal netip.Addr
			for _, address := range snapshot.Addresses() {
				if address.InterfaceIndex == route.InterfaceIndex && address.IP.Is4() {
					controlLocal = address.IP
					break
				}
			}
			gateways = append(gateways, &NATPMP{Server: server, Egress: egress}, &AutoUPnP{Gateway: route.Gateway, Egress: egress, ControlLocal: controlLocal, Observe: observe})
		}
	}
	return gateways
}

type AutoUPnP struct {
	Gateway      netip.Addr
	Egress       string
	ControlLocal netip.Addr
	HTTP         HTTPDo
	Observe      func(r.Event)
	discover     upnpDiscover
	cache        upnpCache
}
type autoToken struct {
	service Service
	token   any
}

func (a *AutoUPnP) Create(ctx context.Context, request r.Request) (r.Lease, error) {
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
			return r.Lease{}, cmp.Or(operation.Err(), last, err)
		}
		client := result.client
		if err := result.err; err != nil {
			if errors.Is(err, errUnauthorized) || operation.Err() != nil {
				return r.Lease{}, err
			}
			candidates.invalidateCached(client.Service)
			client.trace(request, "upnp-probe-rejected", err)
			last = err
			continue
		}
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
			case retryPortConflict, skipConflictingService:
				// The reservation step has exhausted any safe port retry.
				// A conflict leaves the service usable by other endpoints.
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

func (a *AutoUPnP) Renew(ctx context.Context, request r.Request, lease r.Lease) (r.Lease, error) {
	token, ok := lease.Token.(autoToken)
	if !ok {
		return r.Lease{}, r.ErrInvalid
	}
	lease.Token = token.token
	renewed, err := (&UPnP{Service: token.service, HTTP: a.HTTP, Observe: a.Observe}).Renew(ctx, request, lease)
	if err == nil {
		renewed.Token = autoToken{service: token.service, token: renewed.Token}
	}
	return renewed, err
}
func (a *AutoUPnP) Delete(ctx context.Context, request r.Request, lease r.Lease) error {
	token, ok := lease.Token.(autoToken)
	if !ok {
		return r.ErrInvalid
	}
	lease.Token = token.token
	return (&UPnP{Service: token.service, HTTP: a.HTTP}).Delete(ctx, request, lease)
}

func ParseDescription(reader io.Reader, location string, gateway netip.Addr, egress string) ([]Service, error) {
	body, err := io.ReadAll(io.LimitReader(reader, maxXMLBytes+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxXMLBytes {
		return nil, r.ErrInvalidResponse
	}
	base, err := url.Parse(location)
	if err != nil || !validControlURL(location, gateway) {
		return nil, r.ErrInvalidResponse
	}
	parser := descriptionParser{base: base, gateway: gateway, egress: egress}
	decoder := xml.NewDecoder(bytes.NewReader(body))
	for {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			return parser.services, nil
		}
		if err != nil {
			return nil, r.ErrInvalidResponse
		}
		if err := parser.consume(token); err != nil {
			return nil, err
		}
	}
}

// The token state keeps the size/depth limits and service boundaries under one
// owner; URL resolution happens only after a complete supported service.
type descriptionParser struct {
	base      *url.URL
	gateway   netip.Addr
	egress    string
	depth     int
	inService bool
	field     string
	service   Service
	services  []Service
}

func (p *descriptionParser) consume(token xml.Token) error {
	switch value := token.(type) {
	case xml.StartElement:
		p.depth++
		if p.depth > maxXMLDepth {
			return r.ErrInvalidResponse
		}
		p.field = value.Name.Local
		if p.field == "service" {
			if p.inService {
				return r.ErrInvalidResponse
			}
			p.inService = true
			p.service = Service{Gateway: p.gateway, Egress: p.egress}
		}
	case xml.CharData:
		if !p.inService {
			return nil
		}
		switch p.field {
		case "serviceType":
			p.service.Type += strings.TrimSpace(string(value))
		case "controlURL":
			p.service.URL += strings.TrimSpace(string(value))
		}
	case xml.EndElement:
		if value.Name.Local == "service" {
			p.inService = false
			if err := p.finishService(); err != nil {
				return err
			}
		}
		p.field = ""
		p.depth--
	case xml.Directive:
		return r.ErrInvalidResponse
	}
	return nil
}

func (p *descriptionParser) finishService() error {
	switch p.service.Type {
	case WANIPv1, WANIPv2, WANPPP, WANIPv6Firewall:
	default:
		return nil
	}
	relative, err := url.Parse(p.service.URL)
	if err != nil {
		return r.ErrInvalidResponse
	}
	p.service.URL = p.base.ResolveReference(relative).String()
	if !validControlURL(p.service.URL, p.gateway) {
		return r.ErrInvalidResponse
	}
	p.services = append(p.services, p.service)
	if len(p.services) > maxServices {
		return r.ErrInvalidResponse
	}
	return nil
}
