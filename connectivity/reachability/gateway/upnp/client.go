package upnp

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"strconv"
	"strings"
	"time"

	r "github.com/windshare/windshare/connectivity/reachability"
)

const (
	WANIPv1         = "urn:schemas-upnp-org:service:WANIPConnection:1"
	WANIPv2         = "urn:schemas-upnp-org:service:WANIPConnection:2"
	WANPPP          = "urn:schemas-upnp-org:service:WANPPPConnection:1"
	WANIPv6Firewall = "urn:schemas-upnp-org:service:WANIPv6FirewallControl:1"
)

type Service struct {
	URL     string
	Type    string
	Gateway netip.Addr
	Egress  string
}
type Client struct {
	Service Service
	HTTP    HTTPDo
	// Observe must be concurrency-safe and non-blocking when the same Client
	// or shared callback is used across concurrent resource operations.
	Observe func(r.Event)
}
type pinholeToken struct {
	PinholeID string
	endpoint  r.Endpoint
	scope     r.Scope
}

func (t pinholeToken) owns(req r.Request) bool {
	return t.PinholeID != "" && t.endpoint == req.Endpoint && t.scope == req.Scope
}

func (u *Client) trace(req r.Request, kind string, cause error) {
	if u.Observe != nil {
		u.Observe(r.Event{Kind: kind, Endpoint: req.Endpoint, Scope: req.Scope, GatewayID: u.Service.Gateway.String(), Error: cause})
	}
}

func (u *Client) Create(ctx context.Context, request r.Request) (r.Lease, error) {
	external, err := u.probe(ctx, request)
	if err != nil {
		return r.Lease{}, err
	}
	lease, _, err := u.install(ctx, request, external)
	return lease, err
}

// Probe each WAN connection before choosing where to install the rule.
// A connection without a public address cannot provide an ICE candidate.
func (u *Client) probe(ctx context.Context, request r.Request) (netip.Addr, error) {
	local := request.Endpoint.Local.Addr()
	if request.Endpoint.Egress != u.Service.Egress || !u.Service.supports(local) {
		return netip.Addr{}, r.ErrUnavailable
	}
	if local.Is6() {
		return u.probeFirewall(ctx, request, local)
	}
	if request.Scope.Remote.IsValid() {
		return netip.Addr{}, r.ErrUnavailable
	}
	address, err := u.call(ctx, request, "GetExternalIPAddress", nil)
	if err != nil {
		return netip.Addr{}, err
	}
	external, err := netip.ParseAddr(address["NewExternalIPAddress"])
	if err != nil || !external.Is4() || !r.PublicAddress(external) {
		return netip.Addr{}, r.ErrInvalidResponse
	}
	return external, nil
}

var (
	errFirewallDisabled         = fmt.Errorf("%w: IPv6 firewall disabled", r.ErrUnavailable)
	errInboundPinholeProhibited = fmt.Errorf("%w: inbound IPv6 pinholes prohibited by firewall policy", r.ErrUnavailable)
)

func isFirewallPolicyStop(err error) bool {
	return errors.Is(err, errFirewallDisabled) || errors.Is(err, errInboundPinholeProhibited)
}

func (u *Client) probeFirewall(ctx context.Context, request r.Request, local netip.Addr) (netip.Addr, error) {
	status, err := u.call(ctx, request, "GetFirewallStatus", nil)
	if err != nil {
		return netip.Addr{}, err
	}
	enabled, ok := parseUPnPBool(status["FirewallEnabled"])
	if !ok {
		return netip.Addr{}, r.ErrUnavailable
	}
	if !enabled {
		u.trace(request, "upnp-firewall-disabled", nil)
		return netip.Addr{}, errFirewallDisabled
	}
	allowed, ok := parseUPnPBool(status["InboundPinholeAllowed"])
	if !ok {
		return netip.Addr{}, r.ErrUnavailable
	}
	if !allowed {
		u.trace(request, "upnp-pinhole-prohibited", nil)
		return netip.Addr{}, errInboundPinholeProhibited
	}
	return local, nil
}

func isIPv4MappingService(service string) bool {
	switch service {
	case WANIPv1, WANIPv2, WANPPP:
		return true
	default:
		return false
	}
}

func (s Service) supports(local netip.Addr) bool {
	switch {
	case isIPv4MappingService(s.Type):
		return s.Gateway.Is4() && local.Is4()
	case s.Type == WANIPv6Firewall:
		return s.Gateway.Is6() && local.Is6() && r.PublicAddress(local)
	default:
		return false
	}
}

func (u *Client) Renew(ctx context.Context, request r.Request, lease r.Lease) (r.Lease, error) {
	var err error
	if token, ok := lease.Token.(pinholeToken); ok && token.owns(request) {
		_, err = u.call(ctx, request, "UpdatePinhole", map[string]string{"UniqueID": token.PinholeID, "NewLeaseTime": seconds(request.Lifetime)})
		lease.Lifetime = request.Lifetime
	} else if ownsMapping(request, lease) {
		lease, err = u.renewMapping(ctx, request, lease)
	} else {
		return r.Lease{}, r.ErrInvalid
	}
	if err == nil {
		return lease, nil
	}
	// IPv4 readback can resolve an empty acknowledgement or prove loss
	// of ownership. Only a reply still ambiguous after that check needs backoff.
	if errors.Is(err, r.ErrInvalidResponse) && !errors.Is(err, r.ErrLeaseLost) {
		err = fmt.Errorf("%w: %w", r.ErrRenewalUnconfirmed, err)
	}
	return r.Lease{}, err
}

func (u *Client) Delete(ctx context.Context, request r.Request, lease r.Lease) error {
	if token, ok := lease.Token.(pinholeToken); ok && token.owns(request) {
		_, err := u.call(ctx, request, "DeletePinhole", map[string]string{"UniqueID": token.PinholeID})
		return err
	}
	if !ownsMapping(request, lease) {
		return r.ErrInvalid
	}
	_, err := u.call(ctx, request, "DeletePortMapping", portArgs(request, lease.External.Port()))
	return err
}
func (u *Client) createPinhole(ctx context.Context, request r.Request) (r.Lease, error) {
	remoteHost := ""
	remotePort := "0"
	if request.Scope.Remote.IsValid() {
		remoteHost = request.Scope.Remote.Addr().String()
		remotePort = strconv.Itoa(int(request.Scope.Remote.Port()))
	}
	result, err := u.call(ctx, request, "AddPinhole", map[string]string{"RemoteHost": remoteHost, "RemotePort": remotePort, "InternalClient": request.Endpoint.Local.Addr().String(), "InternalPort": strconv.Itoa(int(request.Endpoint.Local.Port())), "Protocol": strconv.Itoa(int(request.Endpoint.Protocol)), "LeaseTime": seconds(request.Lifetime)})
	if err != nil {
		return r.Lease{}, err
	}
	id := result["UniqueID"]
	if _, err = strconv.ParseUint(id, 10, 16); err != nil {
		return r.Lease{}, r.ErrInvalidResponse
	}
	return r.Lease{External: request.Endpoint.Local, Lifetime: request.Lifetime, GatewayID: u.Service.Gateway.String(), ResourceID: "pinhole:" + id, Kind: "ipv6-pinhole", Token: pinholeToken{PinholeID: id, endpoint: request.Endpoint, scope: request.Scope}}, nil
}
func seconds(lifetime time.Duration) string {
	return strconv.FormatInt(int64(lifetime/time.Second), 10)
}

func parseUPnPBool(raw string) (value, ok bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true":
		return true, true
	case "0", "false":
		return false, true
	default:
		return false, false
	}
}
