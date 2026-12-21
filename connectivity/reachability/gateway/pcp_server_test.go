package gateway

import (
	"context"
	"encoding/binary"
	"errors"
	"net/netip"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	r "github.com/windshare/windshare/connectivity/reachability"
)

// Each count describes a separate DHCP server. Warm the cache so these
// scenarios don't depend on the timing of the initial default-router probe.
func provisionedPCP(t *testing.T, counts ...byte) *discoveredPCP {
	t.Helper()
	var options DHCPOptions
	var host byte
	for _, count := range counts {
		options.V4 = append(options.V4, count*4)
		for range count {
			host++
			options.V4 = append(options.V4, 192, 168, 1, host)
		}
	}
	d, gateways := dualStackGateways(t, options)
	p := gateways[0].(*discoveredPCP)
	d.lookup(p.key, p.address)
	synctest.Wait()
	return p
}

func TestPCPServerAddressSelection(t *testing.T) {
	for _, tc := range []struct {
		name      string
		groups    []byte
		responder byte
		delay     time.Duration
	}{
		{"single fast", []byte{1}, 1, 20 * time.Millisecond},
		{"preferred fast", []byte{2}, 1, 20 * time.Millisecond},
		{"preferred delayed", []byte{2}, 1, 1250 * time.Millisecond},
		{"preferred among six", []byte{6}, 1, 400 * time.Millisecond},
		{"only alternate", []byte{2}, 2, 20 * time.Millisecond},
		{"last alternate", []byte{6}, 6, 20 * time.Millisecond},
		{"next independent server", []byte{2, 1}, 3, 20 * time.Millisecond},
		{"all silent", []byte{8}, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := provisionedPCP(t, tc.groups...)
				var mu sync.Mutex
				var sends []byte
				var due time.Time
				active, peak := 0, 0
				p.fallback.Exchange = func(ctx context.Context, _ netip.Addr, dst netip.AddrPort, body []byte) ([]byte, error) {
					host := dst.Addr().As4()[3]
					mu.Lock()
					sends = append(sends, host)
					active++
					peak = max(peak, active)
					if host == 3 && len(tc.groups) > 1 && active > 1 {
						t.Error("independent servers overlapped")
					}
					// A retransmission on the original socket can still read
					// the reply to the first packet at its original due time.
					if host == tc.responder && due.IsZero() {
						due = time.Now().Add(tc.delay)
					}
					arrival := due
					mu.Unlock()
					defer func() { mu.Lock(); active--; mu.Unlock() }()
					if host == tc.responder {
						select {
						case <-time.After(time.Until(arrival)):
							return pcpResponse(body), nil
						case <-ctx.Done():
							return nil, ctx.Err()
						}
					}
					<-ctx.Done()
					return nil, ctx.Err()
				}
				start := time.Now()
				lease, err := p.Create(t.Context(), request())
				elapsed := time.Since(start)
				mu.Lock()
				defer mu.Unlock()
				if active != 0 || peak > 2 || elapsed > r.DefaultOperationTimeout {
					t.Fatalf("active=%d peak=%d elapsed=%v sends=%v", active, peak, elapsed, sends)
				}
				if tc.responder == 0 {
					if !errors.Is(err, context.DeadlineExceeded) || elapsed != r.DefaultOperationTimeout {
						t.Fatalf("silent server: %v after %v, sends=%v", err, elapsed, sends)
					}
					return
				}
				want := netip.AddrPortFrom(netip.AddrFrom4([4]byte{192, 168, 1, tc.responder}), controlPort)
				if err != nil || lease.GatewayID != want.String() || !time.Now().Equal(due) {
					t.Fatalf("winner=%s err=%v elapsed=%v sends=%v", lease.GatewayID, err, elapsed, sends)
				}
				if tc.responder == 1 && tc.delay == 20*time.Millisecond && len(sends) != 1 {
					t.Fatalf("unnecessary extra sends: %v", sends)
				}
				if tc.delay > time.Second && peak != 2 {
					t.Fatal("preferred address was not listening alongside the alternate")
				}
			})
		})
	}
}

func TestPCPServerSkipsDelayOnHardFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := provisionedPCP(t, 3)
		start := time.Now()
		p.fallback.Exchange = func(_ context.Context, _ netip.Addr, dst netip.AddrPort, body []byte) ([]byte, error) {
			if dst.Addr().As4()[3] < 3 {
				return nil, r.ErrUnavailable
			}
			return pcpResponse(body), nil
		}
		if _, err := p.Create(t.Context(), request()); err != nil || !time.Now().Equal(start) {
			t.Fatal(err, time.Since(start))
		}
	})
}

func TestPCPServerOwnsOneMapping(t *testing.T) {
	for _, mode := range []string{"duplicate success", "invalid then valid", "all invalid"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := provisionedPCP(t, 2)
				var mu sync.Mutex
				var nonce [12]byte
				var deletes, renewals, creates []byte
				p.fallback.Exchange = func(ctx context.Context, _ netip.Addr, dst netip.AddrPort, body []byte) ([]byte, error) {
					host := dst.Addr().As4()[3]
					reply := pcpResponse(body)
					mu.Lock()
					if len(creates) == 0 {
						nonce = [12]byte(body[24:36])
					}
					if nonce != [12]byte(body[24:36]) {
						t.Error("mapping nonce changed")
					}
					switch {
					case binary.BigEndian.Uint32(body[4:8]) == 0:
						deletes = append(deletes, host)
						mu.Unlock()
						return reply, nil
					case binary.BigEndian.Uint16(body[42:44]) != 0:
						renewals = append(renewals, host)
						mu.Unlock()
						return reply, nil
					}
					creates = append(creates, host)
					mu.Unlock()
					if host == 1 && mode == "duplicate success" {
						// The original reply is already in flight when the
						// alternate wins. Its mapping must survive cancellation.
						<-ctx.Done()
					}
					if mode == "all invalid" || (mode == "invalid then valid" && host == 1) {
						binary.BigEndian.PutUint16(reply[42:44], 0)
					}
					return reply, nil
				}
				lease, err := p.Create(t.Context(), request())
				if mode == "all invalid" {
					if err == nil || len(deletes) != 1 || len(creates) != 2 {
						t.Fatalf("err=%v deletes=%v creates=%v", err, deletes, creates)
					}
					return
				}
				if err != nil || len(deletes) != 0 || len(creates) != 2 || lease.GatewayID != "192.168.1.2:5351" {
					t.Fatalf("winner=%s err=%v deletes=%v creates=%v", lease.GatewayID, err, deletes, creates)
				}
				renewed, err := p.Renew(t.Context(), request(), lease)
				if err != nil {
					t.Fatal(err)
				}
				if err := p.Delete(t.Context(), request(), renewed); err != nil {
					t.Fatal(err)
				}
				if len(renewals) != 1 || renewals[0] != 2 || len(deletes) != 1 || deletes[0] != 2 {
					t.Fatalf("wrong owner: renewals=%v deletes=%v", renewals, deletes)
				}
			})
		})
	}
}

func TestPCPServerCancellationRetiresBothAddresses(t *testing.T) {
	for _, event := range []string{"withdraw", "network change"} {
		t.Run(event, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := provisionedPCP(t, 4, 1)
				a := r.New(r.Config{Gateways: []r.Gateway{p}})
				defer a.Close(t.Context())
				demand := r.Demand{ID: "download", Endpoint: request().Endpoint, Until: time.Now().Add(r.DefaultDemandTTL), Content: true}
				if err := a.SetDemand(demand); err != nil {
					t.Fatal(err)
				}
				a.Reconcile(t.Context(), nil)
				time.Sleep(r.DefaultHeadStart)

				var mu sync.Mutex
				var sends, stopped, deletes int
				var canceledAt time.Time
				p.fallback.Exchange = func(ctx context.Context, _ netip.Addr, dst netip.AddrPort, body []byte) ([]byte, error) {
					if binary.BigEndian.Uint32(body[4:8]) == 0 {
						if ctx.Err() != nil {
							t.Error("cleanup inherited the canceled demand")
						}
						deletes++
						return pcpResponse(body), nil
					}
					mu.Lock()
					sends++
					mu.Unlock()
					if dst.Addr().As4()[3] == 2 {
						canceledAt = time.Now()
						if event == "withdraw" {
							a.Withdraw(demand.ID)
						} else {
							a.Retire(demand.Endpoint.Generation)
						}
					}
					<-ctx.Done()
					mu.Lock()
					stopped++
					mu.Unlock()
					// Retiring a network can race with replies already read
					// from both sockets. At most one grant may reach cleanup.
					if event == "network change" {
						return pcpResponse(body), nil
					}
					return nil, ctx.Err()
				}
				result := a.Reconcile(t.Context(), func(r.Fact) { t.Error("retired mapping published") })
				if result.FallbackPending || len(a.Facts()) != 0 || sends != 2 || stopped != 2 || !time.Now().Equal(canceledAt) {
					t.Fatalf("sends=%d stopped=%d elapsed after cancellation=%v fallback=%v", sends, stopped, time.Since(canceledAt), result.FallbackPending)
				}
				wantDeletes := 0
				if event == "network change" {
					wantDeletes = 1
				}
				if deletes != wantDeletes {
					t.Fatalf("got %d revocations, want %d", deletes, wantDeletes)
				}
			})
		})
	}
}

func TestPCPServerAvoidsLastMomentSends(t *testing.T) {
	for _, tc := range []struct {
		name      string
		addresses byte
		budget    time.Duration
	}{
		{"retry", 1, pcpRetransmitAfter + 10*time.Millisecond},
		{"alternate", 2, 10 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := provisionedPCP(t, tc.addresses)
				calls := 0
				p.fallback.Exchange = func(ctx context.Context, _ netip.Addr, _ netip.AddrPort, _ []byte) ([]byte, error) {
					calls++
					<-ctx.Done()
					return nil, ctx.Err()
				}
				ctx, cancel := context.WithTimeout(t.Context(), tc.budget)
				defer cancel()
				start := time.Now()
				if _, err := p.Create(ctx, request()); !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != tc.budget || calls != 1 {
					t.Fatalf("calls=%d elapsed=%v err=%v", calls, time.Since(start), err)
				}
			})
		})
	}
}
