package gateway

import (
	"context"
	"encoding/binary"
	"errors"
	"net/netip"
	"testing"
	"time"

	r "github.com/windshare/windshare/connectivity/reachability"
)

func request() r.Request {
	return r.Request{Endpoint: r.Endpoint{Generation: 1, Egress: "7", Local: netip.MustParseAddrPort("192.168.1.2:4000"), Protocol: r.UDP}, Lifetime: 120 * time.Second}
}
func pcpResponse(body []byte) []byte {
	response := make([]byte, 60)
	copy(response, body[:60])
	response[1] = 129
	binary.BigEndian.PutUint32(response[8:12], 100)
	binary.BigEndian.PutUint16(response[42:44], 55000)
	ip := netip.MustParseAddr("8.8.8.8").As16()
	copy(response[44:60], ip[:])
	return response
}
func TestPCPProxyActualTupleRenewRevoke(t *testing.T) {
	ctx := context.Background()
	req := request()
	var requests [][]byte
	p := &PCP{Egress: "7", Server: netip.MustParseAddrPort("192.168.1.1:5351"), Exchange: func(_ context.Context, local netip.Addr, server netip.AddrPort, body []byte) ([]byte, error) {
		if local != req.Endpoint.Local.Addr() || server.Port() != 5351 {
			t.Fatal("egress")
		}
		requests = append(requests, append([]byte(nil), body...))
		response := pcpResponse(body)
		if binary.BigEndian.Uint32(body[4:8]) != 0 {
			binary.BigEndian.PutUint32(response[4:8], 60)
		}
		return response, nil
	}}
	lease, err := p.Create(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if lease.External.Port() != 55000 || lease.Lifetime != time.Minute || lease.Kind != "ipv4-mapping" {
		t.Fatal(lease)
	}
	renewed, err := p.Renew(ctx, req, lease)
	if err != nil {
		t.Fatal(err)
	}
	if err = p.Delete(ctx, req, renewed); err != nil {
		t.Fatal(err)
	}
	if string(requests[0][24:36]) != string(requests[1][24:36]) || binary.BigEndian.Uint16(requests[1][42:44]) != 55000 || binary.BigEndian.Uint32(requests[2][4:8]) != 0 {
		t.Fatal("renewal authority not retained")
	}
}
func TestPCPIPv6FilterAndFailures(t *testing.T) {
	req := request()
	req.Endpoint.Local = netip.MustParseAddrPort("[2606:4700::1]:4000")
	req.Scope.Remote = netip.MustParseAddrPort("[2001:4860::1]:5000")
	p := &PCP{Egress: "7", Server: netip.MustParseAddrPort("[fe80::1%7]:5351"), Nonce: func(b []byte) (int, error) {
		for i := range b {
			b[i] = 1
		}
		return len(b), nil
	}}
	p.Exchange = func(_ context.Context, _ netip.Addr, _ netip.AddrPort, body []byte) ([]byte, error) {
		if len(body) != 84 || body[60] != 3 || body[65] != 128 || binary.BigEndian.Uint16(body[66:68]) != 5000 {
			t.Fatal("filter scope")
		}
		response := pcpResponse(body)
		ip := req.Endpoint.Local.Addr().As16()
		copy(response[44:60], ip[:])
		return response, nil
	}
	lease, err := p.Create(context.Background(), req)
	if err != nil || lease.Kind != "ipv6-pinhole" {
		t.Fatal(lease, err)
	}
	tests := []struct {
		name  string
		alter func([]byte) []byte
	}{
		{"short", func(b []byte) []byte { return b[:20] }},
		{"version", func(b []byte) []byte { b[0] = 1; return b }},
		{"opcode", func(b []byte) []byte { b[1] = 128; return b }},
		{"result", func(b []byte) []byte { b[3] = 2; return b }},
		{"nonce", func(b []byte) []byte { b[24]++; return b }},
		{"protocol", func(b []byte) []byte { b[36] = 6; return b }},
		{"internal", func(b []byte) []byte { b[40]++; return b }},
		{"private-proxy", func(b []byte) []byte { ip := netip.MustParseAddr("10.0.0.1").As16(); copy(b[44:60], ip[:]); return b }},
		{"long-ttl", func(b []byte) []byte { binary.BigEndian.PutUint32(b[4:8], 121); return b }},
		{"zero-port", func(b []byte) []byte { binary.BigEndian.PutUint16(b[42:44], 0); return b }},
		{"short-map", func(b []byte) []byte { return b[:24] }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			p.Exchange = func(_ context.Context, _ netip.Addr, _ netip.AddrPort, body []byte) ([]byte, error) {
				return test.alter(pcpResponse(body)), nil
			}
			if _, err := p.Create(context.Background(), req); err == nil {
				t.Fatal("accepted malformed response")
			}
		})
	}
	p.Exchange = func(context.Context, netip.Addr, netip.AddrPort, []byte) ([]byte, error) {
		return nil, errors.New("network")
	}
	if _, err = p.Create(context.Background(), req); err == nil {
		t.Fatal("network")
	}
	p.Nonce = func([]byte) (int, error) { return 0, errors.New("entropy") }
	if _, err = p.Create(context.Background(), req); err == nil {
		t.Fatal("nonce")
	}
	if _, err = p.Renew(context.Background(), req, r.Lease{}); !errors.Is(err, r.ErrInvalid) {
		t.Fatal(err)
	}
	p.Egress = "wrong"
	if _, err = p.Renew(context.Background(), req, lease); !errors.Is(err, r.ErrUnavailable) {
		t.Fatal(err)
	}
}

func TestPCPRequestWireEncoding(t *testing.T) {
	zeroAddr := [16]byte{}
	v4Unspecified := netip.IPv4Unspecified().As16()

	t.Run("ipv4", func(t *testing.T) {
		req := request()
		req.Scope.Remote = netip.MustParseAddrPort("198.51.100.2:6000")
		var sent [][]byte
		p := &PCP{Egress: "7", Server: netip.MustParseAddrPort("192.168.1.1:5351"), Exchange: func(_ context.Context, _ netip.Addr, _ netip.AddrPort, body []byte) ([]byte, error) {
			sent = append(sent, append([]byte(nil), body...))
			return pcpResponse(body), nil
		}}
		lease, err := p.Create(context.Background(), req)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = p.Renew(context.Background(), req, lease); err != nil {
			t.Fatal(err)
		}
		if err = p.Delete(context.Background(), req, lease); err != nil {
			t.Fatal(err)
		}
		if len(sent) != 3 {
			t.Fatalf("expected 3 PCP requests, got %d", len(sent))
		}
		// RFC 6887 §5 & §11.1: IPv4 Create without a known external address MUST send ::ffff:0.0.0.0 and port 0.
		if gotPort := binary.BigEndian.Uint16(sent[0][42:44]); gotPort != 0 {
			t.Fatalf("IPv4 Create suggested external port = %d, want 0", gotPort)
		}
		if gotAddr := [16]byte(sent[0][44:60]); gotAddr != v4Unspecified {
			t.Fatalf("IPv4 Create suggested external IP = %x, want ::ffff:0.0.0.0 (%x)", gotAddr, v4Unspecified)
		}
		if len(sent[0]) != 84 || sent[0][60] != 3 {
			t.Fatalf("IPv4 Create with Scope.Remote: len = %d, want 84 with FILTER option", len(sent[0]))
		}
		// Renew retains previously assigned external port and IPv4-mapped IP.
		wantV4 := netip.MustParseAddr("8.8.8.8").As16()
		if gotPort := binary.BigEndian.Uint16(sent[1][42:44]); gotPort != 55000 {
			t.Fatalf("IPv4 Renew suggested external port = %d, want 55000", gotPort)
		}
		if gotAddr := [16]byte(sent[1][44:60]); gotAddr != wantV4 {
			t.Fatalf("IPv4 Renew suggested external IP = %x, want %x", gotAddr, wantV4)
		}
		if len(sent[1]) != 84 || sent[1][60] != 3 {
			t.Fatalf("IPv4 Renew with Scope.Remote: len = %d, want 84 with FILTER option", len(sent[1]))
		}
		// RFC 6887 §15.1: Delete (lifetime 0) MUST zero Suggested External Port and Suggested External IP Address.
		if gotLifetime := binary.BigEndian.Uint32(sent[2][4:8]); gotLifetime != 0 {
			t.Fatalf("IPv4 Delete lifetime = %d, want 0", gotLifetime)
		}
		if gotPort := binary.BigEndian.Uint16(sent[2][42:44]); gotPort != 0 {
			t.Fatalf("IPv4 Delete suggested external port = %d, want 0", gotPort)
		}
		if gotAddr := [16]byte(sent[2][44:60]); gotAddr != zeroAddr {
			t.Fatalf("IPv4 Delete suggested external IP = %x, want all-zeros (%x)", gotAddr, zeroAddr)
		}
		// RFC 6887 §13.3: Delete (lifetime 0) MUST NOT include the FILTER option.
		if len(sent[2]) != pcpMapLength {
			t.Fatalf("IPv4 Delete with Scope.Remote: len = %d, want %d (FILTER option omitted)", len(sent[2]), pcpMapLength)
		}
	})

	t.Run("ipv6", func(t *testing.T) {
		req := request()
		req.Endpoint.Local = netip.MustParseAddrPort("[2606:4700::1]:4000")
		req.Scope.Remote = netip.MustParseAddrPort("[2001:4860::1]:5000")
		var sent [][]byte
		p := &PCP{Egress: "7", Server: netip.MustParseAddrPort("[fe80::1%7]:5351"), Exchange: func(_ context.Context, _ netip.Addr, _ netip.AddrPort, body []byte) ([]byte, error) {
			sent = append(sent, append([]byte(nil), body...))
			resp := pcpResponse(body)
			ip := req.Endpoint.Local.Addr().As16()
			copy(resp[44:60], ip[:])
			return resp, nil
		}}
		lease, err := p.Create(context.Background(), req)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = p.Renew(context.Background(), req, lease); err != nil {
			t.Fatal(err)
		}
		if err = p.Delete(context.Background(), req, lease); err != nil {
			t.Fatal(err)
		}
		if len(sent) != 3 {
			t.Fatalf("expected 3 PCP requests, got %d", len(sent))
		}
		if gotPort := binary.BigEndian.Uint16(sent[0][42:44]); gotPort != 0 {
			t.Fatalf("IPv6 Create suggested external port = %d, want 0", gotPort)
		}
		if gotAddr := [16]byte(sent[0][44:60]); gotAddr != zeroAddr {
			t.Fatalf("IPv6 Create suggested external IP = %x, want :: (%x)", gotAddr, zeroAddr)
		}
		if len(sent[0]) != 84 || sent[0][60] != 3 {
			t.Fatalf("IPv6 Create with Scope.Remote: len = %d, want 84 with FILTER option", len(sent[0]))
		}
		wantV6 := req.Endpoint.Local.Addr().As16()
		if gotPort := binary.BigEndian.Uint16(sent[1][42:44]); gotPort != 55000 {
			t.Fatalf("IPv6 Renew suggested external port = %d, want 55000", gotPort)
		}
		if gotAddr := [16]byte(sent[1][44:60]); gotAddr != wantV6 {
			t.Fatalf("IPv6 Renew suggested external IP = %x, want %x", gotAddr, wantV6)
		}
		if len(sent[1]) != 84 || sent[1][60] != 3 {
			t.Fatalf("IPv6 Renew with Scope.Remote: len = %d, want 84 with FILTER option", len(sent[1]))
		}
		if gotLifetime := binary.BigEndian.Uint32(sent[2][4:8]); gotLifetime != 0 {
			t.Fatalf("IPv6 Delete lifetime = %d, want 0", gotLifetime)
		}
		if gotPort := binary.BigEndian.Uint16(sent[2][42:44]); gotPort != 0 {
			t.Fatalf("IPv6 Delete suggested external port = %d, want 0", gotPort)
		}
		if gotAddr := [16]byte(sent[2][44:60]); gotAddr != zeroAddr {
			t.Fatalf("IPv6 Delete suggested external IP = %x, want all-zeros (%x)", gotAddr, zeroAddr)
		}
		// RFC 6887 §13.3: Delete (lifetime 0) MUST NOT include the FILTER option.
		if len(sent[2]) != pcpMapLength {
			t.Fatalf("IPv6 Delete with Scope.Remote: len = %d, want %d (FILTER option omitted)", len(sent[2]), pcpMapLength)
		}
	})
}
