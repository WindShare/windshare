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
	Server   netip.AddrPort
	Egress   string
	Exchange Exchange
}

type pmpAddress struct {
	ip    netip.Addr
	epoch uint32
}

func (p *NATPMP) CreationRouter() netip.Addr { return p.Server.Addr() }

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

func (p *NATPMP) publicAddress(ctx context.Context, local netip.Addr) (pmpAddress, error) {
	response, err := p.exchange(ctx, local, []byte{0, 0})
	if err != nil {
		return pmpAddress{}, err
	}
	if err := ctx.Err(); err != nil {
		return pmpAddress{}, err
	}
	if err = validatePMP(response, 128, 12); err != nil {
		return pmpAddress{}, err
	}
	ip := netip.AddrFrom4([4]byte(response[8:12]))
	if !r.PublicAddress(ip) {
		return pmpAddress{}, r.ErrInvalidResponse
	}
	return pmpAddress{ip: ip, epoch: binary.BigEndian.Uint32(response[4:8])}, nil
}

type pmpMapping struct {
	port     uint16
	lifetime time.Duration
	epoch    uint32
}

func (m pmpMapping) liveAt(epoch uint32) bool {
	return epoch >= m.epoch && time.Duration(epoch-m.epoch)*time.Second < m.lifetime
}

func (p *NATPMP) mapPort(ctx context.Context, endpoint r.Endpoint, suggested uint16, seconds uint32) (pmpMapping, error) {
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
	if err = validatePMP(response, opcode+128, 16); err != nil {
		return pmpMapping{}, err
	}
	if binary.BigEndian.Uint16(response[8:10]) != endpoint.Local.Port() {
		return pmpMapping{}, r.ErrInvalidResponse
	}
	return pmpMapping{
		epoch:    binary.BigEndian.Uint32(response[4:8]),
		port:     binary.BigEndian.Uint16(response[10:12]),
		lifetime: time.Duration(binary.BigEndian.Uint32(response[12:16])) * time.Second,
	}, nil
}

func (p *NATPMP) mapping(ctx context.Context, request r.Request, previous r.Lease, op mappingOperation) r.LeaseResult {
	if err := ctx.Err(); err != nil {
		return r.Failed(err)
	}
	seconds, err := op.lifetimeSeconds(request.Lifetime)
	if err != nil {
		return r.Failed(err)
	}
	local := request.Endpoint.Local
	if request.Endpoint.Egress != p.Egress || !local.Addr().Is4() || request.Scope.Remote.IsValid() || !p.Server.Addr().Is4() {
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
		return r.RollbackInvalidGrant(ctx, p, request, lease, r.DefaultOperationTimeout)
	}

	if mapping.epoch < public.epoch {
		// The write succeeded in the new epoch. Only the address needs
		// confirmation, once and within the original operation deadline.
		fresh, err := p.publicAddress(ctx, local.Addr())
		if err == nil && !mapping.liveAt(fresh.epoch) {
			err = r.ErrInvalidResponse
		}
		if err != nil {
			result := r.RollbackInvalidGrant(ctx, p, request, lease, r.DefaultOperationTimeout)
			result.Err = fmt.Errorf("%w: NAT-PMP epoch reset (%d to %d), address confirmation: %w: %w",
				r.ErrUnavailable, public.epoch, mapping.epoch, err, result.Err)
			return result
		}
		public = fresh
		lease.Restart = &r.ServerRestart{ObservedEpoch: fresh.epoch}
	} else if mapping.epoch < previous.ObservedEpoch() {
		lease.Restart = &r.ServerRestart{ObservedEpoch: mapping.epoch}
	}

	lease.External = netip.AddrPortFrom(public.ip, mapping.port)
	lease.GatewayID = p.Server.String()
	lease.ResourceID = fmt.Sprintf("pmp:%d:%d", request.Endpoint.Protocol, local.Port())
	lease.Kind = "ipv4-mapping"
	lease.GrantEpoch = mapping.epoch
	return r.Granted(lease)
}

func validatePMP(response []byte, opcode byte, length int) error {
	if len(response) != length || response[0] != 0 || response[1] != opcode {
		return r.ErrInvalidResponse
	}
	if result := binary.BigEndian.Uint16(response[2:4]); result != 0 {
		return fmt.Errorf("%w: NAT-PMP result %d", r.ErrUnavailable, result)
	}
	return nil
}
