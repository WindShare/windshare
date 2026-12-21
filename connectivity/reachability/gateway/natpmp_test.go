package gateway

import (
	"context"
	"encoding/binary"
	"errors"
	"net"
	"net/netip"
	"testing"
	"time"

	r "github.com/windshare/windshare/connectivity/reachability"
)

func pmpResponse(body []byte) []byte {
	if len(body) == 2 {
		response := []byte{0, 128, 0, 0, 0, 0, 0, 100, 8, 8, 8, 8}
		return response
	}
	response := make([]byte, 16)
	response[1] = body[1] + 128
	binary.BigEndian.PutUint32(response[4:8], 100)
	copy(response[8:10], body[4:6])
	if binary.BigEndian.Uint32(body[8:12]) != 0 {
		binary.BigEndian.PutUint16(response[10:12], 55000)
	}
	copy(response[12:16], body[8:12])
	return response
}
func TestNATPMPActualPortAndProtocol(t *testing.T) {
	for _, protocol := range []r.Protocol{r.UDP, r.TCP} {
		req := request()
		req.Endpoint.Protocol = protocol
		var bodies [][]byte
		p := &NATPMP{Egress: "7", Server: netip.MustParseAddrPort("192.168.1.1:5351"), Exchange: func(_ context.Context, _ netip.Addr, _ netip.AddrPort, body []byte) ([]byte, error) {
			bodies = append(bodies, append([]byte(nil), body...))
			return pmpResponse(body), nil
		}}
		leaseResult := p.Create(context.Background(), req)
		lease, err := leaseResult.Lease, leaseResult.Err
		if err != nil {
			t.Fatal(err)
		}
		if lease.External.Port() != 55000 || lease.External.Addr().String() != "8.8.8.8" {
			t.Fatal(lease)
		}
		leaseResult = p.Renew(context.Background(), req, lease)
		lease, err = leaseResult.Lease, leaseResult.Err
		if err != nil {
			t.Fatal(err)
		}
		if binary.BigEndian.Uint16(bodies[3][6:8]) != 55000 {
			t.Fatal("renew requested original port")
		}
		if err = p.Delete(context.Background(), req, lease); err != nil {
			t.Fatal(err)
		}
		if len(bodies) != 5 {
			t.Fatalf("expected one deletion packet, got %d total packets", len(bodies))
		}
		del := bodies[4]
		// RFC 6886 §3.4 reserves internal port zero for deleting all mappings.
		if binary.BigEndian.Uint16(del[4:6]) != req.Endpoint.Local.Port() ||
			binary.BigEndian.Uint16(del[6:8]) != 0 || binary.BigEndian.Uint32(del[8:12]) != 0 {
			t.Fatalf("invalid NAT-PMP deletion: %x", del)
		}
	}
}
func TestNATPMPErrors(t *testing.T) {
	req := request()
	p := &NATPMP{Egress: "7", Server: netip.MustParseAddrPort("192.168.1.1:5351")}
	cases := []func([]byte) []byte{
		func(b []byte) []byte { return b[:1] },
		func(b []byte) []byte { b[0] = 1; return b },
		func(b []byte) []byte { b[1] = 0; return b },
		func(b []byte) []byte { b[3] = 2; return b },
		func(b []byte) []byte {
			if len(b) == 12 {
				copy(b[8:12], []byte{10, 0, 0, 1})
			}
			return b
		},
		func(b []byte) []byte {
			if len(b) == 16 {
				b[8]++
			}
			return b
		},
		func(b []byte) []byte {
			if len(b) == 16 {
				b[10] = 0
				b[11] = 0
			}
			return b
		},
		func(b []byte) []byte {
			if len(b) == 16 {
				binary.BigEndian.PutUint32(b[12:16], 121)
			}
			return b
		},
	}
	for i, alter := range cases {
		p.Exchange = func(_ context.Context, _ netip.Addr, _ netip.AddrPort, body []byte) ([]byte, error) {
			return alter(pmpResponse(body)), nil
		}
		if err := p.Create(context.Background(), req).Err; err == nil {
			t.Fatalf("case %d", i)
		}
	}
	p.Exchange = func(context.Context, netip.Addr, netip.AddrPort, []byte) ([]byte, error) {
		return nil, errors.New("network")
	}
	if err := p.Create(context.Background(), req).Err; err == nil {
		t.Fatal("network")
	}
	req.Scope.Remote = netip.MustParseAddrPort("1.1.1.1:4000")
	if err := p.Create(context.Background(), req).Err; !errors.Is(err, r.ErrUnavailable) {
		t.Fatal("restriction")
	}
}

func TestNATPMPProbeRetriedForRemainingDemand(t *testing.T) {
	server, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	gateway := &NATPMP{Egress: "7", Server: server.LocalAddr().(*net.UDPAddr).AddrPort()}
	first := true
	gateway.Exchange = func(ctx context.Context, local netip.Addr, server netip.AddrPort, body []byte) ([]byte, error) {
		if first {
			first = false
			return DatagramExchange(ctx, local, server, body)
		}
		return pmpResponse(body), nil
	}

	now := time.Now()
	authority := r.New(r.Config{Now: func() time.Time { return now }, Gateways: []r.Gateway{gateway}})
	defer authority.Close(t.Context())
	endpoint := request().Endpoint
	endpoint.Local = netip.MustParseAddrPort("127.0.0.1:4000")
	short := r.Demand{ID: "short", Content: true, Endpoint: endpoint, Until: now.Add(r.DefaultHeadStart + time.Second)}
	long := short
	long.ID, long.Until = "long", now.Add(time.Minute)
	for _, demand := range []r.Demand{short, long} {
		if err := authority.SetDemand(demand); err != nil {
			t.Fatal(err)
		}
	}
	authority.Reconcile(t.Context(), nil)
	now = now.Add(r.DefaultHeadStart)
	done := make(chan struct{})
	go func() {
		defer close(done)
		authority.Reconcile(t.Context(), nil)
	}()
	// Receipt proves the first probe is in flight and the longer deadline
	// belongs to it. A shorter owner still needs this same gateway.
	if err := server.SetReadDeadline(time.Now().Add(r.DefaultOperationTimeout)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := server.ReadFromUDP(make([]byte, maxDatagram)); err != nil {
		t.Fatal(err)
	}
	authority.Withdraw(long.ID)
	<-done
	authority.Reconcile(t.Context(), nil)
	if len(authority.Facts()) != 1 {
		t.Fatal("withdrawal abandoned the remaining owner's mapping")
	}
}

func TestNATPMPLeavesRejectedPortUnspecified(t *testing.T) {
	req := request()
	req.ExcludedPorts = []r.ServicePort{{ServiceID: "wan", ExternalPort: req.Endpoint.Local.Port()}}
	p := &NATPMP{Egress: req.Endpoint.Egress, Server: netip.MustParseAddrPort("192.168.1.1:5351"),
		Exchange: func(_ context.Context, _ netip.Addr, _ netip.AddrPort, body []byte) ([]byte, error) {
			if len(body) == 12 && (binary.BigEndian.Uint16(body[4:6]) != req.Endpoint.Local.Port() || binary.BigEndian.Uint16(body[6:8]) != 0) {
				t.Fatalf("unexpected port selection %x", body)
			}
			return pmpResponse(body), nil
		}}
	if result := p.Create(t.Context(), req); result.Status != r.LeaseGranted || result.Lease.External.Port() != 55000 {
		t.Fatal("lost independent assignment", result)
	}
}
