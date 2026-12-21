package upnp

import (
	"context"
	"errors"
	"net/netip"
	"strconv"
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
	URL          string
	Type         string
	Gateway      netip.Addr
	Egress       string
	ControlLocal netip.Addr
}
type Client struct {
	Service Service
	HTTP    HTTPDo
	// Observe must be concurrency-safe and non-blocking when the same Client
	// or shared callback is used across concurrent resource operations.
	Observe func(r.Event)
}
type pinholeToken struct{ PinholeID string }

func (u *Client) trace(req r.Request, kind string, cause error) {
	if u.Observe != nil {
		u.Observe(r.Event{Kind: kind, Endpoint: req.Endpoint, Scope: req.Scope, GatewayID: u.Service.Gateway.String(), Error: cause})
	}
}

func (u *Client) CreationRouter() netip.Addr { return u.Service.Gateway }

func (u *Client) Create(ctx context.Context, request r.Request) r.LeaseResult {
	external, err := u.probe(ctx, request)
	if err != nil {
		return r.Failed(err)
	}
	result, _ := u.install(ctx, request, external)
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
		status, err := u.call(ctx, request, "GetFirewallStatus", nil)
		if err != nil {
			return netip.Addr{}, err
		}
		if status["FirewallEnabled"] != "1" || status["InboundPinholeAllowed"] != "1" {
			return netip.Addr{}, r.ErrUnavailable
		}
		return local, nil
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
		return local.Is4()
	case s.Type == WANIPv6Firewall:
		return local.Is6() && r.PublicAddress(local)
	default:
		return false
	}
}

func unconfirmedRenewal(err error) r.LeaseResult {
	result := transientAfterWrite(err)
	result.Status = r.RenewalUnconfirmed
	return result
}

// Transport failures keep the normal retry cadence. A missing reply
// can still hide a write, unlike a failed dial or explicit rejection.
func renewalWriteFailure(err error) r.LeaseResult {
	if classifyWrite(err) == writeUncertain {
		return transientAfterWrite(err)
	}
	return r.Failed(err)
}

func transientAfterWrite(err error) r.LeaseResult {
	return r.LeaseResult{Status: r.LeaseUnchanged, Outstanding: &r.MappingEvidence{Source: r.UnknownWrite}, Err: err}
}

func (u *Client) Renew(ctx context.Context, request r.Request, lease r.Lease) r.LeaseResult {
	if ownsMapping(request, lease) {
		return u.renewMapping(ctx, request, lease)
	}
	token, ok := lease.Token.(pinholeToken)
	if !ok || token.PinholeID == "" {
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
		return unconfirmedRenewal(err)
	default:
		return renewalWriteFailure(err)
	}
}

func (u *Client) Delete(ctx context.Context, request r.Request, lease r.Lease) error {
	if token, ok := lease.Token.(pinholeToken); ok && token.PinholeID != "" {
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
	return r.Lease{External: request.Endpoint.Local, Lifetime: request.Lifetime, GatewayID: u.Service.Gateway.String(), ResourceID: "pinhole:" + id, Kind: "ipv6-pinhole", Token: pinholeToken{PinholeID: id}}, nil
}
func seconds(lifetime time.Duration) string {
	return strconv.FormatInt(int64(lifetime/time.Second), 10)
}
