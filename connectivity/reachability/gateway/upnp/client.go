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

func (u *Client) CreationRouter() netip.Addr { return u.Service.Gateway }

func (u *Client) ServesPortMapping(serviceID string) bool { return u.Service.URL == serviceID }

func (u *Client) Create(ctx context.Context, request r.Request) r.LeaseResult {
	external, err := u.probe(ctx, request)
	if err != nil {
		return r.Failed(err)
	}
	plan := reservationPlan{request: request}
	result, _ := u.install(ctx, &plan, external)
	result.RejectedPorts = plan.rejected
	return result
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

// Transport failures keep the normal retry cadence. A missing reply
// can still hide a write, unlike a failed dial or explicit rejection.
func renewalWriteFailure(err error) r.LeaseResult {
	if classifyWrite(err) == writeUncertain {
		return r.UnconfirmedRenewal(err, r.RetryNormally)
	}
	return r.Failed(err)
}

func (u *Client) Renew(ctx context.Context, request r.Request, lease r.Lease) r.LeaseResult {
	if ownsMapping(request, lease) {
		return u.renewMapping(ctx, request, lease)
	}
	token, ok := lease.Token.(pinholeToken)
	if !ok || !token.owns(request) {
		return r.Failed(r.ErrInvalid)
	}
	_, err := u.call(ctx, request, "UpdatePinhole", map[string]string{"UniqueID": token.PinholeID, "NewLeaseTime": seconds(request.Lifetime)})
	switch {
	case err == nil:
		lease.Lifetime = request.Lifetime
		return r.Granted(lease)
	case reportsMissingEntry(err):
		return r.Lost(err)
	case errors.Is(err, r.ErrInvalidResponse):
		return r.UnconfirmedRenewal(err, r.RetryWithBackoff)
	default:
		return renewalWriteFailure(err)
	}
}

func (u *Client) Delete(ctx context.Context, request r.Request, lease r.Lease) error {
	if token, ok := lease.Token.(pinholeToken); ok && token.owns(request) {
		_, err := u.call(ctx, request, "DeletePinhole", map[string]string{"UniqueID": token.PinholeID})
		if confirmsAbsence("DeletePinhole", soapNoPinhole, err) {
			return nil
		}
		return err
	}
	absent, err := u.deleteMapping(ctx, request, lease)
	if absent {
		return nil
	}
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

// Older gateways still return textual booleans. UPnP Device Architecture
// 1.1 and 2.0 §2.5 require accepting them even though senders must use 0 or 1.
func parseUPnPBool(raw string) (value, ok bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes":
		return true, true
	case "0", "false", "no":
		return false, true
	default:
		return false, false
	}
}
