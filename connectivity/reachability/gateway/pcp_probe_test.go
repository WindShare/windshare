package gateway

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/netip"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	r "github.com/windshare/windshare/connectivity/reachability"
)

func TestDiscoverySameRouterRecoversLostPCPRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d, gateways := dualStackGateways(t, DHCPOptions{V4: []byte{4, 192, 168, 1, 1}})
		p := gateways[0].(*discoveredPCP)
		var packets [][]byte
		var events []r.Event
		p.fallback.Observe = func(event r.Event) { events = append(events, event) }
		p.fallback.Exchange = func(ctx context.Context, _ netip.Addr, dst netip.AddrPort, body []byte) ([]byte, error) {
			if dst != p.fallback.Server {
				t.Fatal("changed destination", dst)
			}
			packets = append(packets, slices.Clone(body))
			if len(packets) == 1 {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return pcpResponse(body), nil
		}
		start := time.Now()
		ctx, cancel := context.WithTimeout(t.Context(), r.DefaultOperationTimeout)
		defer cancel()
		leaseResult := p.Create(ctx, request())
		lease, err := leaseResult.Lease, leaseResult.Err
		if err != nil || lease.GatewayID != p.fallback.Server.String() {
			t.Fatal(lease, err)
		}
		if len(packets) != 2 || !bytes.Equal(packets[0], packets[1]) || time.Since(start) != pcpRetransmitAfter {
			t.Fatalf("expected a single identical MAP retransmission, packets=%d elapsed=%s", len(packets), time.Since(start))
		}
		if len(d.Changes()) != 0 || len(events) != 1 || events[0].Kind != "pcp-retransmit" || events[0].GatewayID != lease.GatewayID {
			t.Fatalf("unexpected discovery or retransmit event: %v", events)
		}
	})
}

func TestPCPProbeKeepsSocketForLateReply(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		conn, peer := net.Pipe()
		defer peer.Close()
		ctx, cancel := context.WithTimeout(t.Context(), r.DefaultOperationTimeout)
		defer cancel()
		defer closeOnCancel(ctx, conn)()
		msg := []byte{1, 2, 3}
		go func() {
			for range 2 {
				if _, err := peer.Read(make([]byte, maxDatagram)); err != nil {
					return
				}
			}
			_, _ = peer.Write(msg)
		}()
		reply, err := (&PCP{}).transmit(ctx, request(), func(attempt context.Context) ([]byte, error) {
			return sendPCPDatagram(attempt, conn, msg)
		})
		if err != nil || !bytes.Equal(reply, msg) || ctx.Err() != nil {
			t.Fatal("late reply was lost", reply, err)
		}
	})
}

func TestPCPProbeHonorsWithdrawalAndShortDeadline(t *testing.T) {
	for _, withdraw := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			budget := r.DefaultOperationTimeout
			if !withdraw {
				budget = pcpRetransmitAfter / 2
			}
			ctx, cancel := context.WithTimeout(t.Context(), budget)
			defer cancel()
			calls := 0
			p := &PCP{Egress: "7", Server: netip.MustParseAddrPort("192.168.1.1:5351")}
			p.Exchange = func(ctx context.Context, _ netip.Addr, _ netip.AddrPort, _ []byte) ([]byte, error) {
				calls++
				if withdraw {
					cancel()
				}
				<-ctx.Done()
				return nil, ctx.Err()
			}
			if err := p.Create(ctx, request()).Err; ctx.Err() == nil || !errors.Is(err, ctx.Err()) || calls != 1 {
				t.Fatalf("withdraw=%t calls=%d err=%v", withdraw, calls, err)
			}
		})
	}
}

func TestPCPAddressBudgetsPreserveServerIdentity(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// The first server has a silent address and a second address that
		// rejects the request. The remaining time belongs to the next server.
		_, gateways := dualStackGateways(t, DHCPOptions{V4: []byte{8, 192, 168, 1, 1, 192, 168, 1, 2, 4, 192, 168, 1, 3}})
		p := gateways[0].(*discoveredPCP)
		p.DiscoverRouters(r.DefaultRouterFallback)
		synctest.Wait()
		var issued byte
		p.fallback.Nonce = func(b []byte) (int, error) {
			issued++
			b[0] = issued
			return len(b), nil
		}
		var mu sync.Mutex
		var destinations []byte
		var nonces []byte
		p.fallback.Exchange = func(ctx context.Context, _ netip.Addr, server netip.AddrPort, body []byte) ([]byte, error) {
			host := server.Addr().As4()[3]
			mu.Lock()
			destinations = append(destinations, host)
			nonces = append(nonces, body[24])
			mu.Unlock()
			switch host {
			case 1:
				<-ctx.Done()
				return nil, ctx.Err()
			case 2:
				return nil, r.ErrUnavailable
			default:
				return pcpResponse(body), nil
			}
		}
		start := time.Now()
		ctx, cancel := context.WithTimeout(t.Context(), r.DefaultOperationTimeout)
		defer cancel()
		leaseResult := p.Create(ctx, request())
		lease, err := leaseResult.Lease, leaseResult.Err
		if err != nil || time.Since(start) >= r.DefaultOperationTimeout {
			t.Fatalf("creation took %s: %v", time.Since(start), err)
		}
		leaseResult = p.Renew(ctx, request(), lease)
		lease, err = leaseResult.Lease, leaseResult.Err
		if err != nil {
			t.Fatal(err)
		}
		if err := p.Delete(ctx, request(), lease); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(destinations, []byte{1, 2, 3, 3, 3}) || !slices.Equal(nonces, []byte{1, 1, 2, 2, 2}) {
			t.Fatalf("servers=%v nonces=%v", destinations, nonces)
		}
	})
}
