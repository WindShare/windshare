package upnp

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	r "github.com/windshare/windshare/connectivity/reachability"
)

func TestUPnPCreationCancellationWithSurvivingDemand(t *testing.T) {
	for _, tc := range []struct {
		name, serviceType, interrupt string
		rollbackErr                  error
		wantWrites, wantDeletes      int
		wantReady                    bool
	}{
		{"probe", WANIPv1, "GetExternalIPAddress", nil, 1, 0, true},
		{"fixed port", WANIPv1, "AddPortMapping", nil, 1, 0, false},
		{"automatic port", WANIPv2, "AddAnyPortMapping", nil, 1, 0, false},
		{"pinhole", WANIPv6Firewall, "AddPinhole", nil, 1, 0, false},
		{"verified rollback", WANIPv1, "GetSpecificPortMappingEntry", nil, 2, 1, true},
		{"unconfirmed rollback", WANIPv1, "GetSpecificPortMappingEntry", io.ErrUnexpectedEOF, 1, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				route := testUPnPRoute()
				svc := service(tc.serviceType)
				if tc.serviceType == WANIPv6Firewall {
					route, svc = firewallRoute(), ipv6Service(tc.serviceType)
				}
				var a *r.Authority
				var interrupted bool
				var writes, deletes int
				var ready bool
				var failure error
				var hold time.Duration
				auto := &Auto{
					Gateway: route.gateway, Egress: route.egress, DiscoveryLocal: route.local,
					discover: func(_ context.Context, _ upnpRoute, publish func([]Service) bool) error {
						publish([]Service{svc})
						return nil
					},
					HTTP: func(req *http.Request) (*http.Response, error) {
						action, _ := readSOAPRequest(t, req)
						switch action {
						case "AddPortMapping", "AddAnyPortMapping", "AddPinhole":
							writes++
						case "DeletePortMapping":
							deletes++
							if tc.rollbackErr != nil {
								return nil, tc.rollbackErr
							}
						}
						if action == tc.interrupt && !interrupted {
							interrupted = true
							a.Withdraw("leader")
							if !errors.Is(req.Context().Err(), context.Canceled) {
								t.Error("withdrawal did not shorten the operation")
							}
							return nil, req.Context().Err()
						}
						return successfulMapping(req), nil
					},
				}
				a = r.New(r.Config{
					Gateways: []r.Gateway{auto},
					Observe: func(event r.Event) {
						if event.Kind == "gateway-unavailable" {
							failure = event.Error
						}
						if event.Kind == "lease-write-unconfirmed" {
							hold = event.CreationHold
						}
					},
				})
				defer a.Close(t.Context())
				d := r.Demand{ID: "leader", Endpoint: request().Endpoint, Content: true, Until: time.Now().Add(r.DefaultDemandTTL)}
				if tc.serviceType == WANIPv6Firewall {
					d.Endpoint.Local = netip.MustParseAddrPort("[2606:4700::1]:4000")
				}
				if err := a.SetDemand(d); err != nil {
					t.Fatal(err)
				}
				d.ID, d.Until = "survivor", time.Now().Add(r.DefaultHeadStart+r.DefaultOperationTimeout/2)
				if err := a.SetDemand(d); err != nil {
					t.Fatal(err)
				}
				reconcile := func() {
					a.Reconcile(t.Context(), func(r.Fact) { ready = true })
				}
				reconcile()
				time.Sleep(r.DefaultHeadStart)
				reconcile()
				reconcile()
				if !errors.Is(failure, context.Canceled) || (hold > 0) != !tc.wantReady {
					t.Fatalf("unexpected cancellation classification: %v, hold=%s", failure, hold)
				}
				if !interrupted || writes != tc.wantWrites || deletes != tc.wantDeletes || ready != tc.wantReady {
					t.Fatalf("interrupted=%t writes=%d deletes=%d ready=%t", interrupted, writes, deletes, ready)
				}
			})
		})
	}
}

func TestUnconfirmedUPnPWritesSaturateOnlyTheirOwnEgress(t *testing.T) {
	var firstWrites, secondWrites atomic.Int32
	first := &Client{Service: service(WANIPv2), HTTP: func(req *http.Request) (*http.Response, error) {
		if strings.Contains(req.Header.Get("SOAPAction"), "AddAnyPortMapping") {
			firstWrites.Add(1)
			return nil, io.ErrUnexpectedEOF
		}
		return successfulMapping(req), nil
	}}
	second := &Client{Service: service(WANIPv1), HTTP: func(req *http.Request) (*http.Response, error) {
		if strings.Contains(req.Header.Get("SOAPAction"), "AddPortMapping") {
			secondWrites.Add(1)
		}
		return successfulMapping(req), nil
	}}
	second.Service.Egress = "8"

	now := time.Unix(1000, 0)
	gateways := []r.Gateway{first, second}
	a := r.New(r.Config{Gateways: gateways, Now: func() time.Time { return now }})
	defer a.Close(t.Context())
	demand := func(id string, endpoint r.Endpoint) {
		t.Helper()
		if err := a.SetDemand(r.Demand{ID: id, Endpoint: endpoint, Content: true, Until: now.Add(r.DefaultDemandTTL)}); err != nil {
			t.Fatal(err)
		}
	}
	step := func(delta time.Duration) {
		t.Helper()
		now = now.Add(delta)
		for range gateways {
			if !a.Reconcile(t.Context(), nil).FallbackPending {
				return
			}
		}
		t.Fatal("fallback still pending after both gateways")
	}

	// Releasing each batch frees active sockets while their uncertain writes
	// still count against the router. Reserve the base port for a fresh demand.
	const batchSize = 8
	primary := request().Endpoint
	primary.Local = netip.MustParseAddrPort("192.168.1.5:4000")
	for start := 0; start < r.DefaultCapacity; start += batchSize {
		size := min(batchSize, r.DefaultCapacity-start)
		for i := range size {
			ep := primary
			ep.Local = netip.AddrPortFrom(primary.Local.Addr(), primary.Local.Port()+uint16(start+i+1))
			demand(strconv.Itoa(i), ep)
		}
		step(0)
		step(r.DefaultHeadStart)
		if got := int(firstWrites.Load()); got != start+size {
			t.Fatalf("unconfirmed writes = %d, want %d", got, start+size)
		}
		for i := range size {
			a.Withdraw(strconv.Itoa(i))
		}
		step(0)
		step(r.DefaultGrace)
	}

	// A fresh port must still be blocked on the saturated route, even as the
	// other interface reaches its own gateway at the same address.
	other := request().Endpoint
	other.Egress = second.Service.Egress
	demand("saturated", primary)
	demand("independent", other)
	step(0)
	step(r.DefaultHeadStart)
	facts := a.Facts()
	if firstWrites.Load() != r.DefaultCapacity || secondWrites.Load() != 1 || len(facts) != 1 || facts[0].Endpoint != other {
		t.Fatalf("first writes=%d second writes=%d facts=%v", firstWrites.Load(), secondWrites.Load(), facts)
	}
}

func TestMissingMappingOnRollbackAllowsImmediateRefresh(t *testing.T) {
	now := time.Unix(1000, 0)
	var writes, deletes int
	client := &Client{Service: service(WANIPv1), HTTP: func(req *http.Request) (*http.Response, error) {
		action, _, err := readSOAPRequestBody(req.Body)
		if err != nil {
			return nil, err
		}
		switch action {
		case "AddPortMapping":
			writes++
		case "GetSpecificPortMappingEntry":
			if writes == 1 {
				return describedMapping("0", "router"), nil
			}
		case "DeletePortMapping":
			deletes++
			if deletes == 1 {
				return soapFailure("714"), nil
			}
		}
		return successfulMapping(req), nil
	}}
	a := r.New(r.Config{Now: func() time.Time { return now }, Gateways: []r.Gateway{client}})
	defer a.Close(t.Context())
	d := r.Demand{ID: "live", Endpoint: request().Endpoint, Content: true, Until: now.Add(r.DefaultDemandTTL)}
	if err := a.SetDemand(d); err != nil {
		t.Fatal(err)
	}
	var ready []r.Fact
	onReady := func(f r.Fact) { ready = append(ready, f) }
	a.Reconcile(t.Context(), onReady)
	now = now.Add(r.DefaultHeadStart)
	a.Reconcile(t.Context(), onReady)
	if facts := a.Facts(); writes != 1 || deletes != 1 || len(ready) != 0 || len(facts) != 0 {
		t.Fatalf("invalid permanent mapping: writes=%d deletes=%d ready=%v facts=%v", writes, deletes, ready, facts)
	}

	// A confirmed absence lets the same demand recover without waiting for a lease timeout.
	a.RefreshUnavailable([]r.GatewayNetwork{d.Endpoint.GatewayNetwork()})
	a.Reconcile(t.Context(), onReady)
	facts := a.Facts()
	if writes != 2 || deletes != 1 || len(facts) != 1 || facts[0].Endpoint != d.Endpoint {
		t.Fatalf("after refresh: writes=%d deletes=%d facts=%v", writes, deletes, facts)
	}
	if len(ready) != 1 || ready[0] != facts[0] {
		t.Fatalf("ready notifications %v, want %v", ready, facts)
	}
}

func TestFailedRollbackUsesReportedMappingLifetime(t *testing.T) {
	for _, tc := range []struct {
		name, duration string
		hold           time.Duration
		renewal        bool
	}{
		{"permanent", "0", 0, false},
		{"short disabled lease", "5", 5 * time.Second, false},
		{"longer than requested", "180", 180 * time.Second, false},
		{"renewed as permanent", "0", 0, true},
		{"unreadable renewal duration", "", r.DefaultLeaseTTL, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Unix(1000, 0)
			var writes, deletes int
			invalid := !tc.renewal
			client := &Client{Service: service(WANIPv1), HTTP: func(req *http.Request) (*http.Response, error) {
				action, _ := readSOAPRequest(t, req)
				switch action {
				case "AddPortMapping":
					writes++
				case "GetSpecificPortMappingEntry":
					if invalid {
						if tc.duration == "5" {
							return soapReply(req, "<NewInternalClient>192.168.1.2</NewInternalClient><NewInternalPort>4000</NewInternalPort><NewEnabled>0</NewEnabled><NewLeaseDuration>5</NewLeaseDuration>"), nil
						}
						return installedMapping(tc.duration), nil
					}
				case "DeletePortMapping":
					deletes++
					if invalid {
						return nil, io.ErrUnexpectedEOF
					}
				}
				return successfulMapping(req), nil
			}}
			var failure r.Event
			a := r.New(r.Config{Now: func() time.Time { return now }, Gateways: []r.Gateway{client},
				Observe: func(e r.Event) {
					if e.Kind == "lease-permanent-rollback-failed" || e.Kind == "lease-write-unconfirmed" {
						failure = e
					}
				},
			})
			defer a.Close(t.Context())
			d := r.Demand{ID: "live", Endpoint: request().Endpoint, Content: true}
			step := func(delta time.Duration) {
				t.Helper()
				now = now.Add(delta)
				d.Until = now.Add(r.DefaultDemandTTL)
				if err := a.SetDemand(d); err != nil {
					t.Fatal(err)
				}
				a.Reconcile(t.Context(), nil)
			}
			step(0)
			step(r.DefaultHeadStart)
			if tc.renewal {
				invalid = true
				step(r.DefaultLeaseTTL / 2)
			}
			if len(a.Facts()) != 0 || deletes != 1 || failure.CreationHold != tc.hold || failure.RetryAfter != 0 ||
				!errors.Is(failure.Error, io.ErrUnexpectedEOF) {
				t.Fatal("lost cleanup evidence", failure, deletes, a.Facts())
			}
			initialWrites := writes
			invalid = false
			a.Withdraw(d.ID)
			a.Reconcile(t.Context(), nil)
			now = now.Add(r.DefaultGrace)
			a.Reconcile(t.Context(), nil)
			step(0)
			a.RefreshUnavailable([]r.GatewayNetwork{d.Endpoint.GatewayNetwork()})
			boundary := r.DefaultLeaseTTL
			if tc.hold > 0 {
				boundary = min(boundary, tc.hold)
			}
			step(boundary - r.DefaultGrace - time.Nanosecond)
			if writes != initialWrites || len(a.Facts()) != 0 {
				t.Fatal("requested term overrode actual term")
			}
			if tc.hold == 0 {
				step(24 * time.Hour)
				if writes != initialWrites || len(a.Facts()) != 0 {
					t.Fatal("permanent mapping was replayed")
				}
				a.Retire(d.Endpoint.Generation)
				d.Endpoint.Generation++
				step(0)
				step(r.DefaultHeadStart)
			} else {
				step(tc.hold - boundary + time.Nanosecond)
			}
			if writes != initialWrites+1 || len(a.Facts()) != 1 {
				t.Fatal("mapping did not recover", writes, a.Facts())
			}
		})
	}
}

func TestUPnPFullHistoryRecoversForFreshPort(t *testing.T) {
	now := time.Unix(1000, 0)
	original := request().Endpoint
	const reservedBase = 53000
	var writes, rollbacks, checks int
	installed := make(map[string]string)
	client := &Client{Service: service(WANIPv2), HTTP: func(req *http.Request) (*http.Response, error) {
		action, args := readSOAPRequest(t, req)
		port := args["NewExternalPort"]
		switch action {
		case "AddAnyPortMapping":
			writes++
			reserved := strconv.Itoa(reservedBase + writes)
			installed[reserved] = args["NewInternalPort"]
			return soapReply(req, "<NewReservedPort>"+reserved+"</NewReservedPort>"), nil
		case "GetSpecificPortMappingEntry":
			internal, present := installed[port]
			if !present {
				checks++
				external, err := strconv.Atoi(port)
				if err != nil || external <= reservedBase || external > reservedBase+r.DefaultCapacity || args["NewProtocol"] != "UDP" {
					t.Errorf("queried an unknown mapping: %v", args)
				}
				return soapFailure("714"), nil
			}
			if writes > r.DefaultCapacity {
				return successfulMapping(req), nil
			}
			return soapReply(req, "<NewLeaseDuration>0</NewLeaseDuration><NewInternalClient>192.168.1.2</NewInternalClient><NewInternalPort>"+internal+"</NewInternalPort><NewEnabled>1</NewEnabled>"), nil
		case "DeletePortMapping":
			delete(installed, port)
			if writes <= r.DefaultCapacity {
				// The IGD applied the rollback but lost its reply.
				rollbacks++
				return nil, io.ErrUnexpectedEOF
			}
		}
		return successfulMapping(req), nil
	}}
	a := r.New(r.Config{Now: func() time.Time { return now }, Gateways: []r.Gateway{client}})
	defer a.Close(t.Context())
	demand := func(offset int) {
		t.Helper()
		ep := original
		ep.Local = netip.AddrPortFrom(original.Local.Addr(), original.Local.Port()+uint16(offset))
		if err := a.SetDemand(r.Demand{ID: "transfer", Endpoint: ep, Content: true, Until: now.Add(r.DefaultDemandTTL)}); err != nil {
			t.Fatal(err)
		}
	}
	step := func(delta time.Duration) bool {
		now = now.Add(delta)
		return a.Reconcile(t.Context(), nil).FallbackPending
	}
	for i := range r.DefaultCapacity {
		demand(i + 1)
		step(0)
		step(r.DefaultHeadStart)
		a.Withdraw("transfer")
		step(0)
		step(r.DefaultGrace)
	}
	step(r.DefaultLeaseTTL)
	if rollbacks != r.DefaultCapacity || checks != 0 || len(installed) != 0 {
		t.Fatalf("unexpected history: rollbacks=%d checks=%d installed=%d", rollbacks, checks, len(installed))
	}
	demand(0)
	step(0)
	if !step(r.DefaultHeadStart) || checks != 1 || writes != r.DefaultCapacity || rollbacks != r.DefaultCapacity {
		t.Fatalf("expected a read-only history check before retry: checks=%d writes=%d rollbacks=%d", checks, writes, rollbacks)
	}
	step(0)
	if facts := a.Facts(); len(facts) != 1 || facts[0].Endpoint != original || writes != r.DefaultCapacity+1 || checks != 1 {
		t.Fatalf("fresh port did not recover: facts=%v writes=%d checks=%d", facts, writes, checks)
	}
}
