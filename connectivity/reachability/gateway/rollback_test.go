package gateway

import (
	"context"
	"encoding/binary"
	"errors"
	"net/http"
	"net/netip"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	r "github.com/windshare/windshare/connectivity/reachability"
	"github.com/windshare/windshare/connectivity/reachability/gateway/upnp"
)

type mappingWire struct {
	reply                     func([]byte) []byte
	requested, assigned, port int
}

func wireFor(protocol string) mappingWire {
	if protocol == "NAT-PMP" {
		return mappingWire{pmpResponse, 8, 12, 10}
	}
	return mappingWire{pcpResponse, 4, 4, 42}
}

func datagramGateway(protocol string, exchange Exchange) r.Gateway {
	if protocol == "NAT-PMP" {
		return &NATPMP{Egress: request().Endpoint.Egress, Server: provisionedServer(1), Exchange: exchange}
	}
	return &PCP{Egress: request().Endpoint.Egress, Server: provisionedServer(1), Exchange: exchange}
}

func TestDatagramRollbackEvidence(t *testing.T) {
	for _, protocol := range []string{"PCP", "NAT-PMP"} {
		for _, tc := range []struct {
			name      string
			lifetime  uint32
			deleteErr error
		}{
			{"short mapping", 5, context.DeadlineExceeded},
			{"long mapping", 600, r.ErrUnavailable},
			{"confirmed removal", 600, nil},
			{"zero lifetime", 0, nil},
		} {
			t.Run(protocol+"/"+tc.name, func(t *testing.T) {
				var deletes int
				exchange := func(ctx context.Context, _ netip.Addr, _ netip.AddrPort, body []byte) ([]byte, error) {
					if len(body) == 2 {
						return pmpResponse(body), nil
					}
					wire := wireFor(protocol)
					if binary.BigEndian.Uint32(body[wire.requested:]) == 0 {
						deletes++
						if ctx.Err() != nil {
							t.Error("cleanup canceled")
						}
						return wire.reply(body), tc.deleteErr
					}
					reply := wire.reply(body)
					binary.BigEndian.PutUint32(reply[wire.assigned:], tc.lifetime)
					if tc.lifetime > 0 && time.Duration(tc.lifetime)*time.Second <= request().Lifetime {
						clear(reply[wire.port : wire.port+2])
					}
					return reply, nil
				}
				client := datagramGateway(protocol, exchange)
				result := client.Create(t.Context(), request())
				if result.Status != r.LeaseLost || result.Lease.Token != nil || !errors.Is(result.Err, r.ErrInvalidResponse) || !errors.Is(result.Err, r.ErrLeaseLost) {
					t.Fatal("invalid grant retained authority or lost diagnostics", result)
				}
				if (tc.lifetime == 0 && deletes != 0) || (tc.lifetime > 0 && deletes != 1) {
					t.Fatal("rollback count", deletes)
				}
				evidence := result.Outstanding
				if tc.deleteErr == nil {
					if evidence != nil {
						t.Fatal("confirmed absence blocked fallback", evidence)
					}
				} else if evidence == nil || evidence.Source != r.FailedMappingRollback || evidence.Lifetime != time.Duration(tc.lifetime)*time.Second || !errors.Is(result.Err, tc.deleteErr) {
					t.Fatal("missing rollback evidence", result, evidence)
				}
			})
		}
	}
}

// A second protocol can expose the same rule. Only confirmed positive grants
// with an unresolved deletion justify delaying that fallback.
func TestDatagramFallbackAfterRollback(t *testing.T) {
	for _, protocol := range []string{"PCP", "NAT-PMP"} {
		for _, mode := range []string{"silence", "refusal", "removed", "rollback", "renewal"} {
			t.Run(protocol+"/"+mode, func(t *testing.T) {
				now := time.Unix(1000, 0)
				const actual = 3 * time.Minute
				var writes, deletes, fallback int
				var hold r.Event
				server := provisionedServer(1)
				exchange := func(_ context.Context, _ netip.Addr, _ netip.AddrPort, body []byte) ([]byte, error) {
					if len(body) == 2 {
						return pmpResponse(body), nil
					}
					wire := wireFor(protocol)
					reply := wire.reply(body)
					if binary.BigEndian.Uint32(body[wire.requested:]) == 0 {
						deletes++
						if mode == "removed" {
							return reply, nil
						}
						return nil, context.DeadlineExceeded
					}
					writes++
					switch mode {
					case "silence":
						return nil, context.DeadlineExceeded
					case "refusal":
						reply[3] = 2
					default:
						if mode != "renewal" || writes > 1 {
							binary.BigEndian.PutUint32(reply[wire.assigned:], uint32(actual/time.Second))
						}
					}
					return reply, nil
				}
				primary := datagramGateway(protocol, exchange)
				var backup r.Gateway = &NATPMP{Egress: request().Endpoint.Egress, Server: server, Exchange: func(_ context.Context, _ netip.Addr, _ netip.AddrPort, body []byte) ([]byte, error) {
					if len(body) > 2 {
						fallback++
					}
					return pmpResponse(body), nil
				}}
				if protocol == "NAT-PMP" {
					backup = &upnp.Client{Service: upnp.Service{Gateway: server.Addr(), Egress: request().Endpoint.Egress, Type: upnp.WANIPv2, URL: "http://192.168.1.1/ctl"},
						HTTP: func(*http.Request) (*http.Response, error) { fallback++; return nil, r.ErrUnavailable }}
				}
				a := r.New(r.Config{Now: func() time.Time { return now }, Gateways: []r.Gateway{primary, backup}, Observe: func(e r.Event) {
					if e.CreationHold > 0 {
						hold = e
					}
				}})
				defer a.Close(t.Context())
				step := func(delta time.Duration) bool {
					t.Helper()
					now = now.Add(delta)
					if err := a.SetDemand(r.Demand{ID: "download", Endpoint: request().Endpoint, Content: true, Until: now.Add(r.DefaultDemandTTL)}); err != nil {
						t.Fatal(err)
					}
					return a.Reconcile(t.Context(), nil).FallbackPending
				}
				step(0)
				pending := step(r.DefaultHeadStart)
				if mode == "renewal" {
					if len(a.Facts()) != 1 {
						t.Fatal("initial grant missing")
					}
					pending = step(r.DefaultLeaseTTL / 2)
				}
				if mode != "rollback" && mode != "renewal" {
					if pending || fallback != 1 || step(0) || fallback != 1 {
						t.Fatal("ordinary fallback blocked", hold, fallback)
					}
					return
				}
				wantGateway := server.Addr().String()
				if mode == "renewal" {
					wantGateway = server.String()
				}
				if pending || len(a.Facts()) != 0 || hold.CreationHold != actual || deletes != 1 || hold.GatewayID != wantGateway {
					t.Fatal("missing hold", hold, pending, deletes)
				}
				before := writes
				beforeExpiry := now.Add(actual - time.Nanosecond)
				for now.Before(beforeExpiry) {
					a.RefreshUnavailable([]r.GatewayNetwork{request().Endpoint.GatewayNetwork()})
					step(min(r.DefaultDemandTTL/2, beforeExpiry.Sub(now)))
				}
				if writes != before || deletes != 1 || fallback != 0 || len(a.Facts()) != 0 {
					t.Fatal("repeated write", writes, deletes, fallback)
				}
				step(time.Nanosecond)
				if writes != before+1 {
					t.Fatal("did not resume at actual expiry", writes)
				}
			})
		}
	}
}

func TestPCPRollbackSharesProbeDeadline(t *testing.T) {
	const grantDelay = 800 * time.Millisecond
	for _, tc := range []struct {
		name            string
		rollbackDelay   time.Duration
		wantSilentSends int
		wantFallback    time.Duration
	}{
		{"remaining window", 0, 2, r.DefaultOperationTimeout},
		{"no time for retry", 300 * time.Millisecond, 1, r.DefaultOperationTimeout},
		{"too late to probe", 1150 * time.Millisecond, 0, 1950 * time.Millisecond},
		{"cleanup outlives probes", 1500 * time.Millisecond, 0, 2300 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := provisionedPCP(t, 1, 1)
				var grants, deletes, silentSends int
				p.fallback.Exchange = func(ctx context.Context, _ netip.Addr, dst netip.AddrPort, body []byte) ([]byte, error) {
					if dst == provisionedServer(2) {
						silentSends++
						<-ctx.Done()
						return nil, ctx.Err()
					}
					if binary.BigEndian.Uint32(body[4:8]) == 0 {
						deletes++
						time.Sleep(tc.rollbackDelay)
						return nil, r.ErrUnavailable
					}
					grants++
					time.Sleep(grantDelay)
					reply := pcpResponse(body)
					clear(reply[42:44])
					return reply, nil
				}
				other := &NATPMP{Egress: request().Endpoint.Egress, Server: provisionedServer(9),
					Exchange: func(ctx context.Context, _ netip.Addr, _ netip.AddrPort, body []byte) ([]byte, error) {
						if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) != r.DefaultOperationTimeout {
							t.Error("independent gateway inherited a PCP deadline")
						}
						return pmpResponse(body), nil
					},
				}
				a := r.New(r.Config{Gateways: []r.Gateway{p, other}})
				defer a.Close(t.Context())
				if err := a.SetDemand(r.Demand{ID: "download", Endpoint: request().Endpoint, Content: true, Until: time.Now().Add(r.DefaultDemandTTL)}); err != nil {
					t.Fatal(err)
				}
				a.Reconcile(t.Context(), nil)
				time.Sleep(r.DefaultHeadStart)
				start := time.Now()
				for range 3 {
					if !a.Reconcile(t.Context(), nil).FallbackPending {
						break
					}
				}
				if facts := a.Facts(); len(facts) != 1 || facts[0].GatewayID != other.Server.String() {
					t.Fatal("independent gateway did not take over", facts)
				}
				if elapsed := time.Since(start); elapsed != tc.wantFallback || grants != 1 || deletes != 1 || silentSends != tc.wantSilentSends {
					t.Fatalf("fallback after %v, grants=%d deletes=%d silent sends=%d, want %v and %d sends", elapsed, grants, deletes, silentSends, tc.wantFallback, tc.wantSilentSends)
				}
			})
		})
	}
}

func TestPCPRepeatedRollbackKeepsCutoffUntilRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const (
			window = time.Second
			pause  = 100 * time.Millisecond
			hold   = 4 * time.Second
		)
		p := provisionedPCP(t, 1, 1, 1)
		var servers []byte
		var recovered bool
		p.fallback.Exchange = func(ctx context.Context, _ netip.Addr, dst netip.AddrPort, body []byte) ([]byte, error) {
			if binary.BigEndian.Uint32(body[4:8]) == 0 {
				return nil, r.ErrUnavailable
			}
			host := dst.Addr().As4()[3]
			servers = append(servers, host)
			if recovered {
				if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) != pcpRetransmitAfter {
					t.Error("recovery lost its normal first probe window")
				}
				return pcpResponse(body), nil
			}
			if host == 3 {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			time.Sleep(pause)
			reply := pcpResponse(body)
			clear(reply[42:44])
			binary.BigEndian.PutUint32(reply[4:8], uint32(hold/time.Second))
			return reply, nil
		}
		a := r.New(r.Config{Gateways: []r.Gateway{p}})
		defer a.Close(t.Context())
		if err := a.SetDemand(r.Demand{ID: "download", Endpoint: request().Endpoint, Content: true, Until: time.Now().Add(r.DefaultDemandTTL)}); err != nil {
			t.Fatal(err)
		}
		a.Reconcile(t.Context(), nil)
		time.Sleep(r.DefaultHeadStart)
		start := time.Now()
		// Both rollbacks and the silent third server must fit the caller's
		// shorter deadline, even though each server gets a fresh nonce.
		first, cancel := context.WithTimeout(t.Context(), window)
		pending := a.Reconcile(first, nil).FallbackPending
		cancel()
		if pending {
			t.Fatal("probe outlived its original window")
		}
		if elapsed := time.Since(start); elapsed != window || !slices.Equal(servers, []byte{1, 2, 3}) {
			t.Fatalf("probe window %v, servers %v", elapsed, servers)
		}
		recovered = true
		time.Sleep(time.Until(start.Add(pause + hold)))
		a.Reconcile(t.Context(), nil)
		if len(a.Facts()) != 1 || !slices.Equal(servers, []byte{1, 2, 3, 1}) {
			t.Fatal("expired hold did not permit fresh recovery", servers, a.Facts())
		}
	})
}

func TestPCPRollbackIsolatesLogicalServer(t *testing.T) {
	for _, renew := range []bool{false, true} {
		name := "create"
		if renew {
			name = "renew"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := provisionedPCP(t, 1, 2, 1)
				var probes []byte
				var deletes, aliasCalls int
				var held r.Event
				fail := !renew
				p.fallback.Exchange = func(_ context.Context, _ netip.Addr, dst netip.AddrPort, body []byte) ([]byte, error) {
					host := dst.Addr().As4()[3]
					if binary.BigEndian.Uint32(body[4:8]) == 0 {
						if host == 4 {
							return pcpResponse(body), nil
						}
						deletes++
						return nil, context.DeadlineExceeded
					}
					probes = append(probes, host)
					switch host {
					case 1, 2:
						return nil, r.ErrUnavailable
					case 3:
						reply := pcpResponse(body)
						if fail {
							binary.BigEndian.PutUint32(reply[4:8], 600)
						}
						return reply, nil
					default:
						return pcpResponse(body), nil
					}
				}
				alias := &NATPMP{Egress: request().Endpoint.Egress, Server: provisionedServer(2), Exchange: func(context.Context, netip.Addr, netip.AddrPort, []byte) ([]byte, error) {
					aliasCalls++
					return nil, r.ErrUnavailable
				}}
				a := r.New(r.Config{Gateways: []r.Gateway{p, alias}, Observe: func(e r.Event) {
					if e.CreationHold > 0 {
						held = e
					}
				}})
				defer a.Close(t.Context())
				step := func() bool {
					if err := a.SetDemand(r.Demand{ID: "download", Endpoint: request().Endpoint, Content: true, Until: time.Now().Add(r.DefaultDemandTTL)}); err != nil {
						t.Fatal(err)
					}
					return a.Reconcile(t.Context(), nil).FallbackPending
				}
				step()
				time.Sleep(r.DefaultHeadStart)
				pending := step()
				if renew {
					if len(a.Facts()) != 1 {
						t.Fatal("initial grant missing")
					}
					fail = true
					time.Sleep(r.DefaultLeaseTTL / 2)
					step()
					if len(a.Facts()) != 0 {
						t.Fatal("failed renewal still published")
					}
					step()
				} else if pending {
					t.Fatal("independent server still pending after the probe", probes)
				}
				if held.GatewayID != provisionedServer(3).String() || held.CreationHold != 10*time.Minute || deletes != 1 {
					t.Fatal("lost server evidence", held, probes, deletes)
				}
				want := []byte{1, 2, 3, 4}
				if renew {
					want = []byte{1, 2, 3, 3, 1, 4}
				}
				if facts := a.Facts(); len(facts) != 1 || facts[0].GatewayID != provisionedServer(4).String() || !slices.Equal(probes, want) || aliasCalls != 0 {
					t.Fatal("incorrect server selection", facts, probes, aliasCalls)
				}
			})
		})
	}
}

// A canceled creation can still leave one rule behind even if the catalog
// no longer lists both of its control addresses on the next pass.
func TestPCPRollbackSurvivesCancellationAndCatalogChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := provisionedPCP(t, 2)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var writes, deletes int
		p.fallback.Exchange = func(cleanup context.Context, _ netip.Addr, dst netip.AddrPort, body []byte) ([]byte, error) {
			if binary.BigEndian.Uint32(body[4:8]) == 0 {
				deletes++
				cancel()
				if cleanup.Err() != nil || dst != provisionedServer(2) {
					t.Error("wrong cleanup owner", dst, cleanup.Err())
				}
				return nil, context.DeadlineExceeded
			}
			writes++
			reply := pcpResponse(body)
			if dst == provisionedServer(1) {
				clear(reply[42:44])
			} else {
				binary.BigEndian.PutUint32(reply[4:8], 600)
			}
			return reply, nil
		}
		var attempts []netip.AddrPort
		probe := func(host byte) r.Gateway {
			return &NATPMP{Egress: request().Endpoint.Egress, Server: provisionedServer(host), Exchange: func(_ context.Context, _ netip.Addr, dst netip.AddrPort, body []byte) ([]byte, error) {
				if len(body) == 2 {
					attempts = append(attempts, dst)
				}
				return pmpResponse(body), nil
			}}
		}
		a := r.New(r.Config{Gateways: []r.Gateway{p, probe(1), probe(2), probe(9)}})
		defer a.Close(t.Context())
		refresh := func() {
			if err := a.SetDemand(r.Demand{ID: "live", Endpoint: request().Endpoint, Content: true, Until: time.Now().Add(r.DefaultDemandTTL)}); err != nil {
				t.Fatal(err)
			}
		}
		refresh()
		a.Reconcile(ctx, nil)
		time.Sleep(r.DefaultHeadStart)
		a.Reconcile(ctx, nil)
		if ctx.Err() == nil || deletes != 1 || writes != 2 {
			t.Fatal("expected one canceled rollback", writes, deletes)
		}
		// The longer grant came from the second alias. Neither address is safe
		// even after the shorter grant's original term has elapsed.
		for range 5 {
			time.Sleep(r.DefaultDemandTTL / 2)
			refresh()
		}
		p.discovery.mu.Lock()
		p.discovery.entries[p.key].catalog = pcpCatalog{}
		p.discovery.mu.Unlock()
		a.RefreshUnavailable([]r.GatewayNetwork{request().Endpoint.GatewayNetwork()})
		for range 4 {
			a.Reconcile(t.Context(), nil)
		}
		if writes != 2 || deletes != 1 || !slices.Equal(attempts, []netip.AddrPort{provisionedServer(9)}) || len(a.Facts()) != 1 {
			t.Fatal("lost outstanding write", writes, deletes, attempts, a.Facts())
		}
	})
}
