package upnp

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	r "github.com/windshare/windshare/connectivity/reachability"
)

func (publish publishServices) offer(services ...Service) bool {
	candidates := make([]serviceCandidate, len(services))
	for i, svc := range services {
		candidates[i].Service = svc
	}
	return publish(candidates)
}

func TestAutoUPnPConcurrentEndpointsShareOnlyDiscovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		route := testUPnPRoute()
		var discovers, writes, deletes atomic.Int32
		unblock := make(chan struct{})
		client := &Auto{Gateway: route.gateway, Egress: route.egress, DiscoveryLocal: route.local,
			discover: func(ctx context.Context, got upnpRoute, publish publishServices) error {
				discovers.Add(1)
				if got != route {
					return errors.New("unexpected route")
				}
				select {
				case <-unblock:
				case <-ctx.Done():
					return ctx.Err()
				}
				publish.offer(service(WANIPv1))
				return nil
			},
			HTTP: func(req *http.Request) (*http.Response, error) {
				switch action := req.Header.Get("SOAPAction"); {
				case strings.Contains(action, "GetExternalIPAddress"):
					return soapReply(req, "<NewExternalIPAddress>8.8.8.8</NewExternalIPAddress>"), nil
				case strings.Contains(action, "AddPortMapping"):
					writes.Add(1)
				case strings.Contains(action, "GetSpecificPortMappingEntry"):
					return installedMapping("120"), nil
				case strings.Contains(action, "DeletePortMapping"):
					deletes.Add(1)
				}
				return soapReply(req, ""), nil
			},
		}
		leader, cancel := context.WithCancel(t.Context())
		first := make(chan error, 1)
		go func() { err := client.Create(leader, request()).Err; first <- err }()
		synctest.Wait()
		followers := make(chan error, 2)
		for _, proto := range []r.Protocol{r.TCP, r.UDP} {
			go func() {
				req := request()
				req.Endpoint.Protocol = proto
				leaseResult := client.Create(t.Context(), req)
				lease, err := leaseResult.Lease, leaseResult.Err
				if err == nil {
					err = client.Delete(t.Context(), req, lease)
				}
				followers <- err
			}()
		}
		synctest.Wait()
		cancel()
		if err := <-first; !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		close(unblock)
		for range 2 {
			if err := <-followers; err != nil {
				t.Fatal(err)
			}
		}
		if discovers.Load() != 1 || writes.Load() != 2 || deletes.Load() != 2 {
			t.Fatal(discovers.Load(), writes.Load(), deletes.Load())
		}
	})
}

func confirmFirstService(ctx context.Context, cache *upnpCache, route upnpRoute, local netip.Addr, discover upnpDiscover) (Service, error) {
	candidates, err := cache.open(route, local, r.UDP)
	if err != nil {
		return Service{}, err
	}
	defer candidates.close()
	if candidates.cached.valid(time.Now()) {
		return candidates.cached.service, nil
	}
	for {
		first, changed, err := candidates.poll(ctx, discover)
		if err != nil {
			return Service{}, err
		}
		if changed == nil {
			candidates.confirm(first.Service)
			return first.Service, nil
		}
		select {
		case <-ctx.Done():
			return Service{}, ctx.Err()
		case <-changed:
		}
	}
}

func TestUPnPCachePartialDescriptions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		route := firewallRoute()
		v6 := netip.MustParseAddr("2606:4700::1")
		var cache upnpCache
		first, second := make(chan struct{}), make(chan struct{})
		var calls atomic.Int32
		discover := func(ctx context.Context, _ upnpRoute, publish publishServices) error {
			calls.Add(1)
			<-first
			if publish.offer(ipv6Service(WANIPv1)) {
				return errors.New("stopped after inapplicable service")
			}
			select {
			case <-second:
				publish.offer(ipv6Service(WANIPv6Firewall))
			case <-ctx.Done():
				return ctx.Err()
			}
			return nil
		}
		done := make(chan string, 2)
		for range 2 {
			go func() {
				firstService, err := confirmFirstService(t.Context(), &cache, route, v6, discover)
				if err != nil || firstService.Type == "" {
					done <- "missing"
					return
				}
				done <- firstService.Type
			}()
		}
		synctest.Wait()
		close(first)
		synctest.Wait()
		select {
		case got := <-done:
			t.Fatalf("settled on inapplicable description: %s", got)
		default:
		}
		close(second)
		for range 2 {
			if got := <-done; got != WANIPv6Firewall {
				t.Fatal(got)
			}
		}
		if calls.Load() != 1 {
			t.Fatal("duplicated discovery")
		}
	})
}

func TestUPnPCacheExpiryAndIsolation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var cache upnpCache
		route := testUPnPRoute()
		var calls atomic.Int32
		missing := errors.New("no IGD")
		discover := func(ctx context.Context, _ upnpRoute, publish publishServices) error {
			if calls.Add(1) == 1 {
				return missing
			}
			publish.offer(service(WANIPv2))
			return nil
		}
		check := func(key upnpRoute, want int32, wantErr error) {
			t.Helper()
			firstService, err := confirmFirstService(t.Context(), &cache, key, key.local, discover)
			if !errors.Is(err, wantErr) || err == nil && firstService.Type == "" || calls.Load() != want {
				t.Fatal(key, firstService, err, calls.Load(), want)
			}
		}
		check(route, 1, missing)
		check(route, 2, nil)
		check(route, 2, nil)
		time.Sleep(upnpServiceTTL)
		check(route, 3, nil)
		next := route
		next.generation++
		check(next, 4, nil)
		next.egress = "8"
		check(next, 5, nil)
		next.gateway = netip.MustParseAddr("192.168.1.3")
		check(next, 6, nil)
		next.local = netip.MustParseAddr("192.168.1.4")
		check(next, 7, nil)
	})
}

func TestUPnPCacheRecoveryPreservesNewerService(t *testing.T) {
	var cache upnpCache
	route := testUPnPRoute()
	open := func() *upnpCandidates {
		t.Helper()
		candidates, err := cache.open(route, route.local, r.UDP)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(candidates.close)
		return candidates
	}
	original, replacement := service(WANIPv1), service(WANIPv2)
	open().confirm(original)
	retrying, sibling := open(), open()
	retrying.invalidateCached(original)
	sibling.confirm(replacement)
	retrying.confirm(original)
	if got := open().cached.service; got != replacement {
		t.Fatal("late retry replaced the newer service", got)
	}
}

func TestUPnPCacheRetiresLastWaiterAndRejectsLateReply(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var cache upnpCache
		route := testUPnPRoute()
		ctx, cancel := context.WithCancel(t.Context())
		old := make(chan error, 1)
		retired, release := make(chan struct{}), make(chan struct{})
		go func() {
			_, err := confirmFirstService(ctx, &cache, route, route.local, func(ctx context.Context, _ upnpRoute, publish publishServices) error {
				<-ctx.Done()
				close(retired)
				<-release
				publish.offer(service(WANIPv1))
				return nil
			})
			old <- err
		}()
		synctest.Wait()
		cancel()
		if err := <-old; !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		<-retired
		discover := func(_ context.Context, _ upnpRoute, publish publishServices) error {
			publish.offer(service(WANIPv2))
			return nil
		}
		for i := range 2 {
			s, err := confirmFirstService(t.Context(), &cache, route, route.local, discover)
			if err != nil || s.Type != WANIPv2 {
				t.Fatal(s, err)
			}
			if i == 0 {
				close(release)
				synctest.Wait()
			}
		}
	})
}

func TestUPnPCacheEvictsIdleExpiredAndOldestSameGenerationEntries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var cache upnpCache
		routeFor := func(octet byte) upnpRoute {
			return upnpRoute{
				generation: 1,
				egress:     "7",
				gateway:    netip.MustParseAddr("192.168.1.1"),
				local:      netip.AddrFrom4([4]byte{192, 168, 1, octet}),
			}
		}
		// Fill capacity with a mix of unexpired confirmed services and idle
		// terminal-only (expired) entries in the same generation.
		for i := range maxRouteCacheEntries {
			route := routeFor(byte(10 + i))
			if i == 1 || i == 2 {
				req := request()
				req.Endpoint.Local = netip.AddrPortFrom(route.local, 4000)
				cache.markTerminal(route, req)
				continue
			}
			candidates, err := cache.open(route, route.local, r.UDP)
			if err != nil {
				t.Fatal(err)
			}
			candidates.confirm(service(WANIPv1))
			candidates.close()
		}
		// Overflowing capacity must prefer the oldest expired idle entry (i=1)
		// over unexpired confirmed services (i=0).
		overflow1 := routeFor(100)
		c1, err := cache.open(overflow1, overflow1.local, r.UDP)
		if err != nil {
			t.Fatalf("eviction failed with idle expired entries present: %v", err)
		}
		c1.confirm(service(WANIPv1))
		c1.close()
		req1 := request()
		req1.Endpoint.Local = netip.AddrPortFrom(routeFor(11).local, 4000)
		req2 := request()
		req2.Endpoint.Local = netip.AddrPortFrom(routeFor(12).local, 4000)
		if cache.isTerminal(routeFor(11), req1) {
			t.Fatal("oldest expired terminal entry was not evicted first")
		}
		if !cache.isTerminal(routeFor(12), req2) {
			t.Fatal("newer expired terminal entry was evicted prematurely")
		}
		// Touching route 12 keeps route 10 (oldest valid) intact until route 12
		// is evicted next because expired idle entries beat valid ones.
		overflow2 := routeFor(101)
		c2, err := cache.open(overflow2, overflow2.local, r.UDP)
		if err != nil {
			t.Fatal(err)
		}
		c2.confirm(service(WANIPv1))
		c2.close()
		if cache.isTerminal(routeFor(12), req2) {
			t.Fatal("remaining expired terminal entry was not evicted before valid services")
		}
		// Once all entries are valid and idle, the oldest idle entry (route 10) is evicted.
		overflow3 := routeFor(102)
		c3, err := cache.open(overflow3, overflow3.local, r.UDP)
		if err != nil {
			t.Fatalf("eviction failed with idle valid entries present: %v", err)
		}
		c3.close()
		if _, exists := cache.entries[routeFor(10)]; exists {
			t.Fatal("oldest idle valid entry was not evicted")
		}

		// When every slot has an active user, capacity is strictly enforced.
		var busy upnpCache
		var held []*upnpCandidates
		for i := range maxRouteCacheEntries {
			route := routeFor(byte(200 + i))
			it, err := busy.open(route, route.local, r.UDP)
			if err != nil {
				t.Fatal(err)
			}
			held = append(held, it)
		}
		defer func() {
			for _, it := range held {
				it.close()
			}
		}()
		if _, err := busy.open(routeFor(250), routeFor(250).local, r.UDP); !errors.Is(err, r.ErrCapacity) {
			t.Fatalf("busy cache overflow err = %v, want ErrCapacity", err)
		}
	})
}

func TestUPnPCacheCooldownClearsServicesExpiresAndSupersedesOnConfirm(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var cache upnpCache
		route := firewallRoute()
		v6 := netip.MustParseAddr("2001:4860::1")

		// Confirm both UDP and TCP slots, then markCooldown must clear both and block open.
		udp, err := cache.open(route, v6, r.UDP)
		if err != nil {
			t.Fatal(err)
		}
		tcp, err := cache.open(route, v6, r.TCP)
		if err != nil {
			t.Fatal(err)
		}
		fw := ipv6Service(WANIPv6Firewall)
		udp.confirm(fw)
		tcp.confirm(fw)
		udp.close()

		cache.markCooldown(route, errInboundPinholeProhibited)
		if _, err := cache.open(route, v6, r.UDP); !errors.Is(err, errRouteCooldown) || !errors.Is(err, errInboundPinholeProhibited) || !errors.Is(err, r.ErrUnavailable) {
			t.Fatalf("open during cooldown = %v, want errRouteCooldown+errInboundPinholeProhibited", err)
		}

		// A concurrent winner confirming a service must clear the route cooldown.
		tcp.confirm(fw)
		tcp.close()
		if cache.entries[route].cooldown.active(time.Now()) {
			t.Fatal("confirm did not clear route cooldown")
		}
		reopened, err := cache.open(route, v6, r.UDP)
		if err != nil || reopened.cached.service != fw {
			t.Fatalf("confirm did not supersede cooldown: reopened=%+v err=%v", reopened, err)
		}
		reopened.close()

		// Cooldown expires after upnpServiceTTL and is preserved over expired entries during eviction.
		cache.markCooldown(route, errFirewallDisabled)
		routeFor := func(octet byte) upnpRoute {
			return upnpRoute{
				generation: 1,
				egress:     "7",
				gateway:    netip.MustParseAddr("192.168.1.1"),
				local:      netip.AddrFrom4([4]byte{192, 168, 1, octet}),
			}
		}
		for i := range maxRouteCacheEntries - 1 {
			other := routeFor(byte(10 + i))
			if i == 0 {
				req := request()
				req.Endpoint.Local = netip.AddrPortFrom(other.local, 4000)
				cache.markTerminal(other, req)
				continue
			}
			it, err := cache.open(other, other.local, r.UDP)
			if err != nil {
				t.Fatal(err)
			}
			it.confirm(service(WANIPv1))
			it.close()
		}
		overflow := routeFor(200)
		it, err := cache.open(overflow, overflow.local, r.UDP)
		if err != nil {
			t.Fatal(err)
		}
		it.close()
		if _, err := cache.open(route, v6, r.UDP); !errors.Is(err, errRouteCooldown) || !errors.Is(err, errFirewallDisabled) {
			t.Fatalf("active cooldown evicted before expired terminal entry: %v", err)
		}

		time.Sleep(upnpServiceTTL)
		afterTTL, err := cache.open(route, v6, r.UDP)
		if err != nil || afterTTL.cached.valid(time.Now()) {
			t.Fatalf("post-TTL open = %+v err=%v, want uncached candidates", afterTTL, err)
		}
		afterTTL.close()
	})
}

func TestAutoUPnPEmptyScanCooldownLifecycle(t *testing.T) {
	for _, tc := range []struct {
		name         string
		route        upnpRoute
		local        string
		target       netip.AddrPort
		router       string
		location     string
		mismatchType string
		matchType    string
	}{
		{
			name:      "ipv6 zero replies",
			route:     firewallRoute(),
			local:     "[2001:4860::1]:4500",
			target:    netip.MustParseAddrPort("[ff02::c%7]:1900"),
			router:    "[fe80::1%7]:1900",
			location:  "http://[fe80::1]:5000/root.xml",
			matchType: WANIPv6Firewall,
		},
		{
			name:         "ipv6 mismatched family description",
			route:        firewallRoute(),
			local:        "[2001:4860::1]:4501",
			target:       netip.MustParseAddrPort("[ff02::c%7]:1900"),
			router:       "[fe80::1%7]:1900",
			location:     "http://[fe80::1]:5000/root.xml",
			mismatchType: WANIPv1,
			matchType:    WANIPv6Firewall,
		},
		{
			name:      "ipv4 zero replies",
			route:     testUPnPRoute(),
			local:     "192.168.1.2:4000",
			target:    netip.MustParseAddrPort(ssdpIPv4),
			router:    "192.168.1.1:1900",
			location:  "http://192.168.1.1/root.xml",
			matchType: WANIPv1,
		},
		{
			name:         "ipv4 mismatched family description",
			route:        testUPnPRoute(),
			local:        "192.168.1.2:4000",
			target:       netip.MustParseAddrPort(ssdpIPv4),
			router:       "192.168.1.1:1900",
			location:     "http://192.168.1.1/root.xml",
			mismatchType: WANIPv6Firewall,
			matchType:    WANIPv1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var scans atomic.Int32
				var available atomic.Bool
				var mu sync.Mutex
				var events []r.Event
				observe := func(e r.Event) {
					mu.Lock()
					events = append(events, e)
					mu.Unlock()
				}
				auto := &Auto{
					Gateway:        tc.route.gateway,
					Egress:         tc.route.egress,
					DiscoveryLocal: tc.route.local,
					Observe:        observe,
					HTTP:           func(req *http.Request) (*http.Response, error) { return successfulMapping(req), nil },
					discover: func(ctx context.Context, key upnpRoute, publish publishServices) error {
						scans.Add(1)
						socket := &ssdpFixture{target: tc.target}
						serviceKind := tc.mismatchType
						if available.Load() {
							serviceKind = tc.matchType
						}
						if serviceKind != "" {
							socket.replies = []ssdpReply{{source: tc.router, location: tc.location}}
						}
						return searchSSDP(ctx, socket, key, func(*http.Request) (*http.Response, error) {
							if serviceKind == tc.mismatchType {
								body := "<root>" + serviceXML(serviceKind, "/ctl") + serviceXML(serviceKind, "") + "</root>"
								return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
							}
							return ssdpDescription(serviceKind), nil
						}, publish, observe)
					},
				}

				req := request()
				req.Endpoint.Local = netip.MustParseAddrPort(tc.local)
				authority := r.New(r.Config{Gateways: []r.Gateway{auto}, Observe: observe})
				defer authority.Close(t.Context())
				if err := authority.SetDemand(r.Demand{ID: "udp", Content: true, Endpoint: req.Endpoint, Until: time.Now().Add(time.Minute)}); err != nil {
					t.Fatal(err)
				}
				authority.Reconcile(t.Context(), nil)
				time.Sleep(r.DefaultHeadStart)

				// First scan runs full ssdpWindow and records 60s route cooldown.
				start := time.Now()
				authority.Reconcile(t.Context(), nil)
				if elapsed := time.Since(start); elapsed != ssdpWindow || scans.Load() != 1 {
					t.Fatalf("first scan elapsed=%v scans=%d, want %v/1", elapsed, scans.Load(), ssdpWindow)
				}

				// Within 60s, RefreshUnavailable skips in 0ms with cooldown trace.
				start = time.Now()
				authority.RefreshUnavailable([]r.GatewayNetwork{req.Endpoint.GatewayNetwork()})
				authority.Reconcile(t.Context(), nil)
				if elapsed := time.Since(start); elapsed != 0 || scans.Load() != 1 {
					t.Fatalf("RefreshUnavailable during cooldown elapsed=%v scans=%d, want 0/1", elapsed, scans.Load())
				}

				// Within 60s, a new sibling endpoint on the same route skips in 0ms.
				tcpReq := req
				tcpReq.Endpoint.Protocol = r.TCP
				start = time.Now()
				err := auto.Create(t.Context(), tcpReq).Err
				if elapsed := time.Since(start); elapsed != 0 || scans.Load() != 1 {
					t.Fatalf("sibling Create during cooldown elapsed=%v scans=%d, want 0/1", elapsed, scans.Load())
				}
				if !errors.Is(err, errRouteCooldown) || !errors.Is(err, errDiscoveryEmpty) || !errors.Is(err, r.ErrUnavailable) {
					t.Fatalf("cooldown Create err = %v, want errRouteCooldown+errDiscoveryEmpty", err)
				}
				mu.Lock()
				hasCooldownTrace := slices.ContainsFunc(events, func(e r.Event) bool {
					return e.Kind == "upnp-route-cooldown-skipped" &&
						errors.Is(e.Error, errRouteCooldown) &&
						errors.Is(e.Error, errDiscoveryEmpty)
				})
				mu.Unlock()
				if !hasCooldownTrace {
					t.Fatalf("missing upnp-route-cooldown-skipped trace: %+v", events)
				}

				// After upnpServiceTTL expires, the route rescans and can confirm a service.
				available.Store(true)
				time.Sleep(upnpServiceTTL)
				leaseResult := auto.Create(t.Context(), tcpReq)
				lease, err := leaseResult.Lease, leaseResult.Err
				if err != nil || !lease.External.IsValid() || scans.Load() != 2 {
					t.Fatalf("post-TTL Create lease=%+v err=%v scans=%d", lease, err, scans.Load())
				}

				// Re-enter empty cooldown on a fresh generation, then verify generation switch clears it immediately.
				available.Store(false)
				gen2 := req
				gen2.Endpoint.Generation++
				if err := auto.Create(t.Context(), gen2).Err; !errors.Is(err, errDiscoveryEmpty) {
					t.Fatalf("gen2 empty Create err = %v, want errDiscoveryEmpty", err)
				}
				if err := auto.Create(t.Context(), gen2).Err; !errors.Is(err, errRouteCooldown) {
					t.Fatalf("gen2 repeat Create err = %v, want errRouteCooldown", err)
				}
				available.Store(true)
				gen3 := gen2
				gen3.Endpoint.Generation++
				leaseResult = auto.Create(t.Context(), gen3)
				lease, err = leaseResult.Lease, leaseResult.Err
				if err != nil || !lease.External.IsValid() || scans.Load() != 4 {
					t.Fatalf("generation switch Create lease=%+v err=%v scans=%d", lease, err, scans.Load())
				}
			})
		})
	}
}

func TestAutoUPnPEmptyScanCooldownGuards(t *testing.T) {
	const v6Router = "[fe80::1%7]:1900"
	const v6Location = "http://[fe80::1]:5000/root.xml"
	v6Target := netip.MustParseAddrPort("[ff02::c%7]:1900")
	route := firewallRoute()
	v6Req := request()
	v6Req.Endpoint.Local = netip.MustParseAddrPort("[2001:4860::1]:4600")

	for _, tc := range []struct {
		name          string
		cancelMidScan bool
		firstSocket   func() *ssdpFixture
		firstDesc     HTTPDo
		firstSOAP     HTTPDo
	}{
		{
			name:        "udp read error",
			firstSocket: func() *ssdpFixture { return &ssdpFixture{target: v6Target, readErr: errors.New("socket failed")} },
		},
		{
			name: "partial udp send error",
			firstSocket: func() *ssdpFixture {
				return &ssdpFixture{
					target: v6Target,
					writeErr: func(version string) error {
						if version == "2" {
							return errors.New("igd2 send failed")
						}
						return nil
					},
				}
			},
		},
		{
			name: "description http non-200",
			firstSocket: func() *ssdpFixture {
				return &ssdpFixture{target: v6Target, replies: []ssdpReply{{source: v6Router, location: v6Location}}}
			},
			firstDesc: func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
			},
		},
		{
			name: "description http timeout",
			firstSocket: func() *ssdpFixture {
				return &ssdpFixture{target: v6Target, replies: []ssdpReply{{source: v6Router, location: v6Location}}}
			},
			firstDesc: func(req *http.Request) (*http.Response, error) {
				<-req.Context().Done()
				return nil, req.Context().Err()
			},
		},
		{
			name: "description malformed xml",
			firstSocket: func() *ssdpFixture {
				return &ssdpFixture{target: v6Target, replies: []ssdpReply{{source: v6Router, location: v6Location}}}
			},
			firstDesc: func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("<root>"))}, nil
			},
		},
		{
			name:          "context canceled during scan",
			cancelMidScan: true,
			firstSocket:   func() *ssdpFixture { return &ssdpFixture{target: v6Target} },
		},
		{
			name: "truncated by maxDiscoveryReplies noise",
			firstSocket: func() *ssdpFixture {
				return &ssdpFixture{
					target:  v6Target,
					replies: slices.Repeat([]ssdpReply{{source: "[fe80::99%7]:1900", location: v6Location}}, maxDiscoveryReplies),
				}
			},
		},
		{
			name: "truncated by maxDescriptionURLs",
			firstSocket: func() *ssdpFixture {
				return &ssdpFixture{
					target: v6Target,
					replies: []ssdpReply{
						{source: v6Router, location: "http://[fe80::1]:5000/a"},
						{source: v6Router, location: "http://[fe80::1]:5000/b"},
						{source: v6Router, location: "http://[fe80::1]:5000/c"},
					},
				}
			},
			firstDesc: func(*http.Request) (*http.Response, error) { return ssdpDescription(WANIPv1), nil },
		},
		{
			name: "matching service found but soap probe failed transiently",
			firstSocket: func() *ssdpFixture {
				return &ssdpFixture{target: v6Target, replies: []ssdpReply{{source: v6Router, location: v6Location}}}
			},
			firstDesc: func(*http.Request) (*http.Response, error) { return ssdpDescription(WANIPv6Firewall), nil },
			firstSOAP: func(*http.Request) (*http.Response, error) { return nil, io.ErrUnexpectedEOF },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var scans atomic.Int32
				var firstAttempt atomic.Bool
				firstAttempt.Store(true)
				auto := &Auto{
					Gateway:        route.gateway,
					Egress:         route.egress,
					DiscoveryLocal: route.local,
					HTTP: func(req *http.Request) (*http.Response, error) {
						if firstAttempt.Load() && tc.firstSOAP != nil {
							return tc.firstSOAP(req)
						}
						return successfulMapping(req), nil
					},
					discover: func(ctx context.Context, key upnpRoute, publish publishServices) error {
						if scans.Add(1) == 1 {
							return searchSSDP(ctx, tc.firstSocket(), key, tc.firstDesc, publish, nil)
						}
						socket := &ssdpFixture{target: v6Target, replies: []ssdpReply{{source: v6Router, location: v6Location}}}
						return searchSSDP(ctx, socket, key, func(*http.Request) (*http.Response, error) {
							return ssdpDescription(WANIPv6Firewall), nil
						}, publish, nil)
					},
				}

				firstCtx := t.Context()
				if tc.cancelMidScan {
					var cancel context.CancelFunc
					firstCtx, cancel = context.WithTimeout(firstCtx, ssdpRetryDelay/2)
					defer cancel()
				}
				if err := auto.Create(firstCtx, v6Req).Err; err == nil {
					t.Fatal("first Create unexpectedly succeeded")
				}
				firstAttempt.Store(false)

				// None of the error/cancel/truncation/probe-failure cases may write a cooldown.
				leaseResult := auto.Create(t.Context(), v6Req)
				lease, err := leaseResult.Lease, leaseResult.Err
				if err != nil || !lease.External.IsValid() || scans.Load() != 2 {
					t.Fatalf("second Create lease=%+v err=%v scans=%d, want immediate rescan success", lease, err, scans.Load())
				}
			})
		})
	}
}

func TestUPnPCacheEmptyScanPreservesConfirmedServiceAndPolicyCooldown(t *testing.T) {
	route := firewallRoute()
	v6 := netip.MustParseAddr("2001:4860::1")

	t.Run("preserves concurrent confirmed service", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var cache upnpCache
			release := make(chan struct{})
			done := make(chan error, 1)
			go func() {
				_, err := confirmFirstService(t.Context(), &cache, route, v6, func(ctx context.Context, _ upnpRoute, _ publishServices) error {
					<-release
					return errDiscoveryEmpty
				})
				done <- err
			}()
			synctest.Wait()

			winner, err := cache.open(route, v6, r.UDP)
			if err != nil {
				t.Fatal(err)
			}
			winner.confirm(ipv6Service(WANIPv6Firewall))
			winner.close()

			close(release)
			if err := <-done; !errors.Is(err, errDiscoveryEmpty) {
				t.Fatalf("empty scan err = %v, want errDiscoveryEmpty", err)
			}
			reopened, err := cache.open(route, v6, r.UDP)
			if err != nil || reopened.cached.service != ipv6Service(WANIPv6Firewall) {
				t.Fatalf("empty scan overwrote confirmed service: reopened=%+v err=%v", reopened, err)
			}
			reopened.close()
		})
	})

	t.Run("preserves concurrent policy cooldown cause", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var cache upnpCache
			release := make(chan struct{})
			done := make(chan error, 1)
			go func() {
				_, err := confirmFirstService(t.Context(), &cache, route, v6, func(ctx context.Context, _ upnpRoute, _ publishServices) error {
					<-release
					return errDiscoveryEmpty
				})
				done <- err
			}()
			synctest.Wait()

			cache.markCooldown(route, errFirewallDisabled)
			close(release)
			if err := <-done; !errors.Is(err, errDiscoveryEmpty) {
				t.Fatalf("empty scan err = %v, want errDiscoveryEmpty", err)
			}
			if _, err := cache.open(route, v6, r.UDP); !errors.Is(err, errRouteCooldown) || !errors.Is(err, errFirewallDisabled) || errors.Is(err, errDiscoveryEmpty) {
				t.Fatalf("open err = %v, want preserved errFirewallDisabled cooldown", err)
			}
		})
	})
}
