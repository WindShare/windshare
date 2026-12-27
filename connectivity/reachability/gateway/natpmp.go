package gateway

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
	"time"

	r "github.com/windshare/windshare/connectivity/reachability"
)

type NATPMP struct {
	Sources  r.GatewaySources
	Server   netip.AddrPort
	Egress   string
	Exchange Exchange
}

var _ r.Selector = (*NATPMP)(nil)

func (p *NATPMP) Applicable(request r.Request) bool {
	local := request.Endpoint.Local.Addr()
	return request.Endpoint.Egress == p.Egress && local.Is4() && !request.Scope.Remote.IsValid() &&
		p.Server.Addr().Is4() && p.Sources.AllowsEndpoint(request.Endpoint)
}

// Each endpoint can query the same server concurrently. Only ordered replies
// from one operation can locate a reset between its address and MAP requests.
type pmpExchange struct {
	*NATPMP
	previousEpoch uint32
	latestEpoch   uint32
	restart       *r.ServerRestart
}

func (p *pmpExchange) observe(epoch uint32) {
	if epoch < p.latestEpoch {
		p.restart = &r.ServerRestart{GatewayID: p.Server.String(), BeforeEpoch: p.latestEpoch}
	} else if p.restart == nil && epoch < p.previousEpoch {
		p.restart = &r.ServerRestart{GatewayID: p.Server.String()}
	}
	p.latestEpoch = epoch
	if p.restart != nil {
		p.restart.ObservedEpoch = epoch
	}
}

func (p *NATPMP) CreationRouter() netip.Addr { return p.Server.Addr() }

// RFC 6886 §3.4 ignores the external port on deletion. Neither a new
// socket generation nor a different suggested port distinguishes the rule.
func (p *NATPMP) EndpointMappingServer() netip.AddrPort { return p.Server }

func (p *NATPMP) Create(ctx context.Context, request r.Request) r.LeaseResult {
	return p.mapping(ctx, request, r.Lease{}, createMapping)
}
func (p *NATPMP) Renew(ctx context.Context, request r.Request, lease r.Lease) r.LeaseResult {
	return p.mapping(ctx, request, lease, renewMapping)
}
func (p *NATPMP) Delete(ctx context.Context, request r.Request, lease r.Lease) error {
	return p.mapping(ctx, request, lease, deleteMapping).Err
}

func (p *NATPMP) exchange(ctx context.Context, local netip.Addr, body []byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, errors.Join(errDatagramNotSent, err)
	}
	exchange := p.Exchange
	if exchange == nil {
		exchange = DatagramExchange
	}
	return exchange(ctx, local, p.Server, body)
}

type pmpAddress struct {
	ip    netip.Addr
	epoch uint32
}

func (p *pmpExchange) publicAddress(ctx context.Context, local netip.Addr) (pmpAddress, error) {
	response, err := p.exchange(ctx, local, []byte{0, 0})
	if err != nil {
		return pmpAddress{}, err
	}
	if err := ctx.Err(); err != nil {
		return pmpAddress{}, err
	}
	if err = p.acceptReply(response, 128, 12, 0); err != nil {
		return pmpAddress{}, err
	}
	ip := netip.AddrFrom4([4]byte(response[8:12]))
	if !r.PublicAddress(ip) {
		return pmpAddress{}, r.ErrInvalidResponse
	}
	return pmpAddress{ip: ip, epoch: p.latestEpoch}, nil
}

type pmpMapping struct {
	port     uint16
	lifetime time.Duration
	epoch    uint32
}

func (m pmpMapping) liveAt(epoch uint32) bool {
	return epoch >= m.epoch && time.Duration(epoch-m.epoch)*time.Second < m.lifetime
}

func (p *pmpExchange) mapPort(ctx context.Context, endpoint r.Endpoint, suggested uint16, seconds uint32) (pmpMapping, error) {
	opcode := byte(1)
	if endpoint.Protocol == r.TCP {
		opcode = 2
	}
	body := make([]byte, 12)
	body[1] = opcode
	binary.BigEndian.PutUint16(body[4:6], endpoint.Local.Port())
	binary.BigEndian.PutUint16(body[6:8], suggested)
	binary.BigEndian.PutUint32(body[8:12], seconds)
	response, err := p.exchange(ctx, endpoint.Local.Addr(), body)
	if err != nil {
		return pmpMapping{}, err
	}
	if err = p.acceptReply(response, opcode+128, 16, endpoint.Local.Port()); err != nil {
		return pmpMapping{}, err
	}
	return pmpMapping{
		epoch:    p.latestEpoch,
		port:     binary.BigEndian.Uint16(response[10:12]),
		lifetime: time.Duration(binary.BigEndian.Uint32(response[12:16])) * time.Second,
	}, nil
}

func (p *NATPMP) mapping(ctx context.Context, request r.Request, previous r.Lease, op mappingOperation) r.LeaseResult {
	exchange := pmpExchange{NATPMP: p, previousEpoch: previous.ObservedEpoch()}
	result := exchange.run(ctx, request, previous, op)
	result.Restart = exchange.restart
	if op == renewMapping && result.Restart != nil && result.Status == r.LeaseUnchanged {
		// The original handle is obsolete even if the new write is uncertain.
		result.Status = r.LeaseLost
	}
	return result
}

func (p *pmpExchange) run(ctx context.Context, request r.Request, previous r.Lease, op mappingOperation) r.LeaseResult {
	if err := ctx.Err(); err != nil {
		return r.Failed(err)
	}
	seconds, err := op.lifetimeSeconds(request.Lifetime)
	if err != nil {
		return r.Failed(err)
	}
	local := request.Endpoint.Local
	if !p.Applicable(request) {
		return r.Failed(r.ErrUnavailable)
	}
	var public pmpAddress
	var suggested uint16
	if op != deleteMapping {
		public, err = p.publicAddress(ctx, local.Addr())
		if err != nil {
			return r.Failed(err)
		}
		if previous.External.IsValid() {
			suggested = previous.External.Port()
		} else if !request.PortExcluded("", local.Port()) {
			// NAT-PMP cannot distinguish WAN services. A zero suggestion
			// leaves a conflicting port out of the request.
			suggested = local.Port()
		}
	}
	mapping, err := p.mapPort(ctx, request.Endpoint, suggested, seconds)
	if err != nil {
		return op.failure(err)
	}
	if op == deleteMapping {
		// RFC 6886 §3.4 requires both fields to be zero to confirm removal.
		if mapping.lifetime != 0 || mapping.port != 0 {
			return r.Failed(r.ErrInvalidResponse)
		}
		return r.LeaseResult{}
	}
	if mapping.lifetime == 0 {
		return r.Lost(fmt.Errorf("%w: %w", r.ErrLeaseLost, r.ErrInvalidResponse))
	}
	// Revocation identifies the rule by internal endpoint, even when the
	// external address was learned before the router reset its mapping table.
	lease := r.Lease{Renewal: r.ReapplyMapping, Lifetime: mapping.lifetime}
	if mapping.port == 0 || mapping.lifetime > request.Lifetime {
		return r.RollbackInvalidGrant(ctx, p.NATPMP, request, lease, r.DefaultOperationTimeout)
	}

	if mapping.epoch < public.epoch {
		// The write succeeded in the new epoch. Only the address needs
		// confirmation, once and within the original operation deadline.
		fresh, err := p.publicAddress(ctx, local.Addr())
		if err == nil && !mapping.liveAt(fresh.epoch) {
			err = r.ErrInvalidResponse
		}
		if err != nil {
			result := r.RollbackInvalidGrant(ctx, p.NATPMP, request, lease, r.DefaultOperationTimeout)
			result.Err = fmt.Errorf("%w: NAT-PMP epoch reset (%d to %d), address confirmation: %w: %w",
				r.ErrUnavailable, public.epoch, mapping.epoch, err, result.Err)
			return result
		}
		public = fresh
	}

	lease.External = netip.AddrPortFrom(public.ip, mapping.port)
	lease.GatewayID = p.Server.String()
	lease.ResourceID = fmt.Sprintf("pmp:%d:%d", request.Endpoint.Protocol, local.Port())
	lease.Kind = "ipv4-mapping"
	lease.GrantEpoch = mapping.epoch
	lease.AddressEpoch = public.epoch
	return r.Granted(lease)
}

func (p *pmpExchange) acceptReply(response []byte, opcode byte, length int, internalPort uint16) error {
	if len(response) != length || response[0] != 0 || response[1] != opcode {
		return r.ErrInvalidResponse
	}
	if internalPort != 0 && binary.BigEndian.Uint16(response[8:10]) != internalPort {
		return r.ErrInvalidResponse
	}
	// Even a negative response carries the gateway clock (RFC 6886 §3.5).
	p.observe(binary.BigEndian.Uint32(response[4:8]))
	if result := binary.BigEndian.Uint16(response[2:4]); result != 0 {
		return fmt.Errorf("%w: NAT-PMP result %d", r.ErrUnavailable, result)
	}
	return nil
}
