package gateway

import (
	"context"
	"encoding/binary"
	"errors"
	"net/netip"
	"testing"
	"testing/synctest"
	"time"

	r "github.com/windshare/windshare/connectivity/reachability"
)

func TestNATPMPRechecksOnlyAddressAcrossRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const lifetime = 20 * time.Second
		var reads, writes, deletes int
		var ready r.Event
		p := &NATPMP{Egress: request().Endpoint.Egress, Server: provisionedServer(1)}
		p.Exchange = func(ctx context.Context, _ netip.Addr, _ netip.AddrPort, body []byte) ([]byte, error) {
			reply := pmpResponse(body)
			switch {
			case len(body) == 2:
				reads++
				if reads%2 == 0 {
					// Both the original and refreshed address look public. Only
					// the response after the write belongs to its epoch.
					if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) != r.DefaultOperationTimeout-time.Second {
						t.Error("address confirmation got a new budget")
					}
					time.Sleep(250 * time.Millisecond)
					binary.BigEndian.PutUint32(reply[4:8], 2)
					copy(reply[8:12], []byte{8, 8, 4, byte(writes)})
				}
			case binary.BigEndian.Uint32(body[8:12]) == 0:
				deletes++
			default:
				writes++
				time.Sleep(time.Second)
				binary.BigEndian.PutUint32(reply[4:8], 1)
				binary.BigEndian.PutUint32(reply[12:16], uint32(lifetime/time.Second))
			}
			return reply, nil
		}
		a := r.New(r.Config{Gateways: []r.Gateway{p}, Observe: func(e r.Event) {
			if e.Kind == "lease-ready" {
				ready = e
			}
		}})
		defer a.Close(t.Context())
		if err := a.SetDemand(r.Demand{ID: "download", Endpoint: request().Endpoint, Content: true, Until: time.Now().Add(r.DefaultDemandTTL)}); err != nil {
			t.Fatal(err)
		}
		a.Reconcile(t.Context(), nil)
		time.Sleep(r.DefaultHeadStart)
		for i, addr := range []string{"8.8.4.1:55000", "8.8.4.2:55000"} {
			issued := time.Now()
			ready = r.Event{}
			a.Reconcile(t.Context(), nil)
			facts := a.Facts()
			if len(facts) != 1 || facts[0].External.String() != addr || !facts[0].ExpiresAt.Equal(issued.Add(lifetime)) {
				t.Fatal("incorrect address or extended grant", facts)
			}
			if !ready.ServerRestarted || ready.ServerEpoch != 1 || reads != 2*(i+1) || writes != i+1 || deletes != 0 {
				t.Fatal("unexpected restart handling", ready, reads, writes, deletes)
			}
			time.Sleep(time.Until(issued.Add(lifetime / 2)))
		}
	})
}

func TestNATPMPAddressRecheckOrdersSiblingGrants(t *testing.T) {
	const (
		oldEpoch       = 100
		grantEpoch     = 0
		confirmedEpoch = 1
	)
	for _, tc := range []struct {
		name        string
		tcpEpoch    uint32
		first       r.Protocol
		recheckErr  error
		rollbackErr error
	}{
		{"new TCP published", confirmedEpoch, r.TCP, nil, nil},
		{"new TCP in flight", confirmedEpoch, r.UDP, nil, nil},
		{"old TCP published", oldEpoch, r.TCP, nil, nil},
		{"old TCP in flight", oldEpoch, r.UDP, nil, nil},
		{"timeout with new TCP published", confirmedEpoch, r.TCP, context.DeadlineExceeded, nil},
		{"timeout with new TCP in flight", confirmedEpoch, r.UDP, context.DeadlineExceeded, r.ErrUnavailable},
		{"timeout with old TCP published", oldEpoch, r.TCP, context.DeadlineExceeded, r.ErrUnavailable},
		{"timeout with old TCP in flight", oldEpoch, r.UDP, context.DeadlineExceeded, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				udp := request().Endpoint
				tcp := udp
				tcp.Protocol = r.TCP
				// Public address queries carry no protocol. Two local addresses
				// distinguish the callers while keeping the same gateway and egress.
				tcp.Local = netip.MustParseAddrPort("192.168.1.3:4000")
				reset, tcpReply, settled := make(chan struct{}), make(chan struct{}), make(chan struct{})
				var udpCalls, tcpCalls int
				p := &NATPMP{Egress: udp.Egress, Server: provisionedServer(1)}
				p.Exchange = func(_ context.Context, local netip.Addr, _ netip.AddrPort, body []byte) ([]byte, error) {
					reply := pmpResponse(body)
					if len(body) != 2 && binary.BigEndian.Uint32(body[8:]) == 0 {
						if local == udp.Local.Addr() {
							return reply, tc.rollbackErr
						}
						return reply, nil
					}
					epoch := uint32(oldEpoch)
					if local == tcp.Local.Addr() {
						tcpCalls++
						epoch = tc.tcpEpoch
						if tcpCalls == 1 && epoch == confirmedEpoch {
							<-reset
						}
						if tcpCalls == 2 {
							close(tcpReply)
							if tc.first == r.UDP {
								<-settled
							}
						}
					} else {
						udpCalls++
						switch udpCalls {
						case 2:
							epoch = grantEpoch
							close(reset)
						case 3:
							<-tcpReply
							if tc.first == r.TCP {
								<-settled
							}
							if tc.recheckErr != nil {
								return nil, tc.recheckErr
							}
							epoch = confirmedEpoch
						}
					}
					binary.BigEndian.PutUint32(reply[4:8], epoch)
					return reply, nil
				}
				a := r.New(r.Config{Gateways: []r.Gateway{p}, Observe: func(e r.Event) {
					if e.Endpoint.Protocol == tc.first && (e.Kind == "lease-ready" || e.Kind == "gateway-unavailable") {
						close(settled)
					}
				}})
				defer a.Close(t.Context())
				for id, endpoint := range map[string]r.Endpoint{"udp": udp, "tcp": tcp} {
					if err := a.SetDemand(r.Demand{ID: id, Endpoint: endpoint, Content: true, Until: time.Now().Add(r.DefaultDemandTTL)}); err != nil {
						t.Fatal(err)
					}
				}
				a.Reconcile(t.Context(), nil)
				time.Sleep(r.DefaultHeadStart)
				a.Reconcile(t.Context(), nil)
				facts := a.Facts()
				var haveTCP, haveUDP bool
				for _, fact := range facts {
					haveTCP = haveTCP || fact.Endpoint == tcp
					haveUDP = haveUDP || fact.Endpoint == udp
				}
				if haveTCP != (tc.tcpEpoch == confirmedEpoch) || haveUDP != (tc.recheckErr == nil) {
					t.Fatal("wrong mappings after restart", facts)
				}
				if tc.tcpEpoch == oldEpoch {
					return
				}
				a.Reconcile(t.Context(), nil)
				if udpCalls != 3 || tcpCalls != 2 {
					t.Fatal("unexpected recheck or reinstallation", udpCalls, tcpCalls)
				}
			})
		})
	}
}

func TestNATPMPRenewalDetectsResetSinceAddressConfirmation(t *testing.T) {
	// Both grants are dated at zero. Only the intervening address confirmation
	// reveals that the next renewal belongs to a different gateway epoch.
	epochs := []uint32{
		100, 0, 1, // initial address, grant, confirmed address
		0, 0, // renewal address and grant
	}
	p := &NATPMP{Egress: request().Endpoint.Egress, Server: provisionedServer(1)}
	p.Exchange = func(_ context.Context, _ netip.Addr, _ netip.AddrPort, body []byte) ([]byte, error) {
		if len(epochs) == 0 {
			t.Fatal("unexpected gateway request")
		}
		reply := pmpResponse(body)
		binary.BigEndian.PutUint32(reply[4:8], epochs[0])
		epochs = epochs[1:]
		return reply, nil
	}
	first := p.Create(t.Context(), request())
	if first.Err != nil || first.Lease.GrantEpoch != 0 || first.Lease.ObservedEpoch() != 1 {
		t.Fatal("lost confirmation", first)
	}
	next := p.Renew(t.Context(), request(), first.Lease)
	if next.Err != nil || next.Restart == nil || next.Lease.ObservedEpoch() != 0 || len(epochs) != 0 {
		t.Fatal("missed second reset", next)
	}
}

func TestNATPMPRestartRequiresConfirmedAddressOrRemoval(t *testing.T) {
	const grantEpoch = 3
	const lifetime = 7 * time.Second
	for _, tc := range []struct {
		name      string
		readErr   error
		removeErr error
	}{
		{"second restart", r.ErrInvalidResponse, nil},
		{"nonpublic address", r.ErrInvalidResponse, r.ErrUnavailable},
		{"expired grant", r.ErrInvalidResponse, nil},
		{"timeout", context.DeadlineExceeded, context.DeadlineExceeded},
		{"canceled after write", context.Canceled, r.ErrUnavailable},
		{"malformed removal", r.ErrInvalidResponse, r.ErrInvalidResponse},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var reads, writes, deletes int
			p := &NATPMP{Egress: request().Endpoint.Egress, Server: provisionedServer(1)}
			p.Exchange = func(op context.Context, _ netip.Addr, _ netip.AddrPort, body []byte) ([]byte, error) {
				reply := pmpResponse(body)
				switch {
				case len(body) == 2:
					reads++
					if reads == 1 {
						return reply, nil
					}
					binary.BigEndian.PutUint32(reply[4:8], grantEpoch)
					switch tc.name {
					case "nonpublic address":
						copy(reply[8:12], []byte{10, 0, 0, 1})
					case "expired grant":
						binary.BigEndian.PutUint32(reply[4:8], grantEpoch+uint32(lifetime/time.Second))
					case "timeout":
						return nil, context.DeadlineExceeded
					default:
						binary.BigEndian.PutUint32(reply[4:8], grantEpoch-1)
					}
				case binary.BigEndian.Uint32(body[8:12]) == 0:
					deletes++
					if op.Err() != nil {
						t.Fatal("rollback inherited cancellation")
					}
					if tc.name == "malformed removal" {
						binary.BigEndian.PutUint16(reply[10:12], 55000)
						return reply, nil
					}
					return reply, tc.removeErr
				default:
					writes++
					binary.BigEndian.PutUint32(reply[4:8], grantEpoch)
					binary.BigEndian.PutUint32(reply[12:16], uint32(lifetime/time.Second))
					if tc.name == "canceled after write" {
						cancel()
					}
				}
				return reply, nil
			}
			got := p.Create(ctx, request())
			wantReads := 2
			if ctx.Err() != nil {
				wantReads = 1
			}
			if got.Status != r.LeaseLost || got.Lease.External.IsValid() || !errors.Is(got.Err, tc.readErr) ||
				!errors.Is(got.Err, r.ErrLeaseLost) || reads != wantReads || writes != 1 || deletes != 1 {
				t.Fatal("unresolved address", got, reads, writes, deletes)
			}
			if got.Restart == nil || got.Restart.GatewayID != p.Server.String() {
				t.Fatal("rollback lost reset evidence", got.Restart)
			}
			if tc.removeErr == nil {
				if got.Outstanding != nil {
					t.Fatal("confirmed removal blocked fallback", got.Outstanding)
				}
			} else if m := got.Outstanding; m == nil || m.Source != r.FailedMappingRollback || m.Lifetime != lifetime || !errors.Is(got.Err, tc.removeErr) {
				t.Fatal("lost grant evidence", got, m)
			}
		})
	}
}

func TestNATPMPFailedRenewalEpochEvidence(t *testing.T) {
	for _, tc := range []struct {
		name         string
		addressEpoch uint32
		mapReply     func([]byte) ([]byte, error)
		reset        bool
		pending      bool
	}{
		{"reset before lost reply", 0, func([]byte) ([]byte, error) { return nil, context.DeadlineExceeded }, true, true},
		{"ordinary lost reply", 100, func([]byte) ([]byte, error) { return nil, context.DeadlineExceeded }, false, true},
		{"refusal after reset", 100, func(reply []byte) ([]byte, error) {
			reply[3] = 2
			clear(reply[10:])
			return reply, nil
		}, true, false},
		{"wrong internal port", 100, func(reply []byte) ([]byte, error) {
			reply[8]++
			return reply, nil
		}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &NATPMP{Egress: request().Endpoint.Egress, Server: provisionedServer(1)}
			p.Exchange = func(_ context.Context, _ netip.Addr, _ netip.AddrPort, body []byte) ([]byte, error) {
				reply := pmpResponse(body)
				if len(body) == 2 {
					binary.BigEndian.PutUint32(reply[4:8], tc.addressEpoch)
					return reply, nil
				}
				clear(reply[4:8])
				return tc.mapReply(reply)
			}
			old := r.Lease{GatewayID: p.Server.String(), GrantEpoch: 100, External: netip.MustParseAddrPort("8.8.8.8:55000")}
			got := p.Renew(t.Context(), request(), old)
			if (got.Restart != nil) != tc.reset || (got.Status == r.LeaseLost) != tc.reset || (got.Outstanding != nil) != tc.pending {
				t.Fatal("reset and write evidence must be independent", got)
			}
		})
	}
}

func TestNATPMPRestartLimitsOnlyOriginalRouterUntilExpiry(t *testing.T) {
	const lifetime = 7 * time.Second
	for phase, failedWrite := range map[string]int{"create": 1, "renew": 2} {
		t.Run(phase, func(t *testing.T) {
			now := time.Unix(1000, 0)
			var writes, deletes, sameRouter, independent int
			p := &NATPMP{Egress: request().Endpoint.Egress, Server: provisionedServer(1)}
			p.Exchange = func(_ context.Context, _ netip.Addr, _ netip.AddrPort, body []byte) ([]byte, error) {
				reply := pmpResponse(body)
				switch {
				case len(body) == 2:
					if writes == failedWrite && deletes == 0 {
						return nil, context.DeadlineExceeded
					}
				case binary.BigEndian.Uint32(body[8:12]) == 0:
					deletes++
					return nil, context.DeadlineExceeded
				default:
					writes++
					if writes == failedWrite {
						binary.BigEndian.PutUint32(reply[4:8], 1)
						binary.BigEndian.PutUint32(reply[12:16], uint32(lifetime/time.Second))
					}
				}
				return reply, nil
			}
			same := &PCP{Egress: p.Egress, Server: p.Server, Exchange: func(_ context.Context, _ netip.Addr, _ netip.AddrPort, body []byte) ([]byte, error) {
				sameRouter++
				return pcpResponse(body), nil
			}}
			other := &NATPMP{Egress: p.Egress, Server: provisionedServer(2), Exchange: func(context.Context, netip.Addr, netip.AddrPort, []byte) ([]byte, error) {
				independent++
				return nil, r.ErrUnavailable
			}}
			a := r.New(r.Config{Now: func() time.Time { return now }, Gateways: []r.Gateway{p, same, other}})
			defer a.Close(t.Context())
			step := func(delta time.Duration) {
				t.Helper()
				now = now.Add(delta)
				if err := a.SetDemand(r.Demand{ID: "download", Endpoint: request().Endpoint, Content: true, Until: now.Add(r.DefaultDemandTTL)}); err != nil {
					t.Fatal(err)
				}
				a.Reconcile(t.Context(), nil)
			}
			step(0)
			step(r.DefaultHeadStart)
			if phase == "renew" {
				if len(a.Facts()) != 1 {
					t.Fatal("initial mapping not published")
				}
				step(r.DefaultLeaseTTL / 2)
			}
			step(0)
			step(lifetime - time.Nanosecond)
			if len(a.Facts()) != 0 || writes != failedWrite || deletes != 1 || sameRouter != 0 || independent != 1 {
				t.Fatal("incorrect recovery scope", a.Facts(), writes, deletes, sameRouter, independent)
			}
			step(time.Nanosecond)
			if len(a.Facts()) != 1 || writes != failedWrite+1 {
				t.Fatal("mapping did not recover at the granted lifetime", a.Facts(), writes)
			}
		})
	}
}
