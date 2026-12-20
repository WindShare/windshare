package gateway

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
type UPnP struct {
	Service Service
	HTTP    HTTPDo
	Observe func(r.Event)
}
type upnpToken struct{ PinholeID string }

func (u *UPnP) trace(req r.Request, kind string, cause error) {
	if u.Observe != nil {
		u.Observe(r.Event{Kind: kind, Endpoint: req.Endpoint, Scope: req.Scope, GatewayID: u.Service.Gateway.String(), Error: cause})
	}
}

func (u *UPnP) Create(ctx context.Context, request r.Request) (r.Lease, error) {
	external, err := u.probe(ctx, request)
	if err != nil {
		return r.Lease{}, err
	}
	lease, _, err := u.install(ctx, request, external)
	return lease, err
}

// Probe each WAN connection before choosing where to install the rule.
// A connection without a public address cannot provide an ICE candidate.
func (u *UPnP) probe(ctx context.Context, request r.Request) (netip.Addr, error) {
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

func (s Service) supports(local netip.Addr) bool {
	switch s.Type {
	case WANIPv1, WANIPv2, WANPPP:
		return local.Is4()
	case WANIPv6Firewall:
		return local.Is6() && r.PublicAddress(local)
	}
	return false
}

func (u *UPnP) Renew(ctx context.Context, request r.Request, lease r.Lease) (r.Lease, error) {
	if token, ok := lease.Token.(upnpToken); ok && token.PinholeID != "" {
		_, err := u.call(ctx, request, "UpdatePinhole", map[string]string{"UniqueID": token.PinholeID, "NewLeaseTime": seconds(request.Lifetime)})
		if err != nil {
			return r.Lease{}, err
		}
		lease.Lifetime = request.Lifetime
		return lease, nil
	}
	_, writeErr := u.call(ctx, request, "AddPortMapping", mappingArgs(request, lease.External.Port()))
	if writeErr != nil {
		// A lost request may leave the old rule untouched. Preserve its
		// original expiry on transport failure. For a malformed reply (e.g.
		// empty ACK), require the same read-back as initial installation.
		if !errors.Is(writeErr, r.ErrInvalidResponse) {
			return r.Lease{}, writeErr
		}
		u.trace(request, "upnp-renewal-unconfirmed", writeErr)
	}
	result, err := u.call(ctx, request, "GetSpecificPortMappingEntry", portArgs(request, lease.External.Port()))
	if err != nil {
		// An unavailable verification does not revoke a known unexpired lease.
		return r.Lease{}, errors.Join(writeErr, err)
	}
	return u.verifyMapping(ctx, request, lease, result)
}

func (u *UPnP) Delete(ctx context.Context, request r.Request, lease r.Lease) error {
	if token, ok := lease.Token.(upnpToken); ok && token.PinholeID != "" {
		_, err := u.call(ctx, request, "DeletePinhole", map[string]string{"UniqueID": token.PinholeID})
		return err
	}
	_, err := u.call(ctx, request, "DeletePortMapping", portArgs(request, lease.External.Port()))
	return err
}
func (u *UPnP) createPinhole(ctx context.Context, request r.Request) (r.Lease, error) {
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
	return r.Lease{External: request.Endpoint.Local, Lifetime: request.Lifetime, GatewayID: u.Service.Gateway.String(), ResourceID: "pinhole:" + id, Kind: "ipv6-pinhole", Token: upnpToken{PinholeID: id}}, nil
}
func seconds(lifetime time.Duration) string {
	return strconv.FormatInt(int64(lifetime/time.Second), 10)
}
