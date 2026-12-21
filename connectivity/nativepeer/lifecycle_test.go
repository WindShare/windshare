package nativepeer

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	pion "github.com/pion/webrtc/v4"
	"github.com/windshare/windshare/connectivity/networkstate"
	"github.com/windshare/windshare/connectivity/pionpeer"
	"github.com/windshare/windshare/connectivity/reachability"
	"github.com/windshare/windshare/connectivity/socketauthority"
	"github.com/windshare/windshare/connectivity/v2signal"
	"github.com/windshare/windshare/core/session/protocolsession"
)

type mappedGateway struct{ deletes atomic.Int32 }

func (g *mappedGateway) Create(_ context.Context, request reachability.Request) reachability.LeaseResult {
	return reachability.Granted(reachability.Lease{External: netip.MustParseAddrPort("8.8.8.8:4242"), Lifetime: time.Minute, GatewayID: "fake", ResourceID: "mapping", Kind: "pcp"})
}
func (g *mappedGateway) Renew(ctx context.Context, request reachability.Request, _ reachability.Lease) reachability.LeaseResult {
	return g.Create(ctx, request)
}
func (g *mappedGateway) Delete(context.Context, reachability.Request, reachability.Lease) error {
	g.deletes.Add(1)
	return nil
}
func TestMappingFactsAreFrozenOnlyIntoFreshAttemptAndRetainedOnlyForSelectedLane(t *testing.T) {
	h := newHarness(t)
	gateway := &mappedGateway{}
	h.native.config.Reachability = reachability.New(reachability.Config{Now: func() time.Time { return h.now }, Gateways: []reachability.Gateway{gateway}})
	req := request(1)
	changes, _ := h.native.SetDemand(req.ProtocolSessionID, req.Binding.PeerPathID, true, false)
	_, _ = h.native.NewPeerConnection(context.Background(), req)
	if len(h.requests[0].MappedEndpoints) != 0 {
		t.Fatal("mapping appeared before gateway response")
	}
	h.native.Maintain(context.Background())
	h.now = h.now.Add(3 * time.Second)
	h.native.Maintain(context.Background())
	select {
	case change := <-changes:
		if !change.LocalMappingReady {
			t.Fatal(change)
		}
	default:
		t.Fatal("missing mapping readiness")
	}
	if len(h.requests[0].MappedEndpoints) != 0 {
		t.Fatal("late mapping mutated active snapshot")
	}
	_, _ = h.native.NewPeerConnection(context.Background(), request(2))
	second := h.requests[1]
	var sawUDP, sawTCP bool
	for _, endpoint := range second.MappedEndpoints {
		switch endpoint.Protocol {
		case "udp":
			if endpoint.Local != second.SocketLease.Endpoints()[0] {
				t.Fatal(second.MappedEndpoints)
			}
			sawUDP = true
		case "tcp":
			if endpoint.Local != second.SocketLease.TCPEndpoints()[0] {
				t.Fatal(second.MappedEndpoints)
			}
			sawTCP = true
		}
	}
	if len(second.MappedEndpoints) != 2 || !sawUDP || !sawTCP {
		t.Fatal(second.MappedEndpoints)
	}
	second.Observe(pionpeer.Event{Pair: &pionpeer.PairFacts{LocalAddress: "8.8.8.8", LocalPort: 4242, Protocol: "udp"}})
	h.native.SetAdmitted(req.ProtocolSessionID, req.Binding.PeerPathID, true)
	h.now = h.now.Add(4 * time.Second)
	h.native.Maintain(context.Background())
	var retained int
	for _, fact := range h.native.config.Reachability.Facts() {
		if fact.GatewayID != "" {
			retained++
			if fact.Endpoint.Protocol != reachability.UDP {
				t.Fatal("unselected TCP mapping retained", fact)
			}
		}
	}
	if retained != 1 {
		t.Fatal("admitted mapping lost its lease", retained)
	}
	if err := h.native.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if gateway.deletes.Load() != 2 {
		t.Fatal("final demand did not revoke exact leases", gateway.deletes.Load())
	}
	if _, err := h.native.NewPeerConnection(context.Background(), request(3)); err == nil {
		t.Fatal("closed owner reopened")
	}
	if err := h.native.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
}
func TestSenderMaintenancePublishesOnlyNewLocalFacts(t *testing.T) {
	h := newHarness(t)
	session := [16]byte{1}
	pathID := v2signal.PeerPathID{2}
	h.native.flushSessionControls(context.Background(), session, nil)
	changes, _ := h.native.SetDemand(session, pathID, true, false)
	_ = changes
	path := h.native.paths[pathKey{session, pathID}]
	notify(path, Change{LocalMappingReady: true})
	var sent []protocolsession.PeerPathControl
	send := func(_ context.Context, body []byte) error {
		control, err := protocolsession.DecodePeerPathControl(body)
		if err == nil {
			sent = append(sent, control)
		}
		return err
	}
	h.native.flushSessionControls(context.Background(), session, send)
	if len(sent) != 1 || sent[0].Kind != protocolsession.PeerPathMappingReady {
		t.Fatal(sent)
	}
	notify(path, Change{RemoteMappingReady: true})
	h.native.flushSessionControls(context.Background(), session, send)
	if len(sent) != 1 {
		t.Fatal("remote mapping echoed")
	}
	notify(path, Change{LocalNetworkChanged: true, NetworkGenerationID: 2})
	h.native.flushSessionControls(context.Background(), session, send)
	if len(sent) != 2 || sent[1].Kind != protocolsession.PeerPathNetworkChanged {
		t.Fatal(sent)
	}
	// Remote control colliding with an unread local network change must not
	// suppress PeerPathNetworkChanged or echo PeerPathMappingReady.
	notify(path, Change{LocalNetworkChanged: true, NetworkGenerationID: 3})
	notify(path, Change{RemoteMappingReady: true})
	h.native.flushSessionControls(context.Background(), session, send)
	if len(sent) != 3 || sent[2].Kind != protocolsession.PeerPathNetworkChanged {
		t.Fatalf("coalesced local network change + remote mapping sent = %+v", sent)
	}
	// A newer local network transition supersedes an unread prior-generation mapping.
	notify(path, Change{LocalMappingReady: true, NetworkGenerationID: 3})
	notify(path, Change{LocalNetworkChanged: true, NetworkGenerationID: 4})
	h.native.flushSessionControls(context.Background(), session, send)
	if len(sent) != 4 || sent[3].Kind != protocolsession.PeerPathNetworkChanged {
		t.Fatalf("superseded local mapping + local network change sent = %+v", sent)
	}
	// Same-generation local mapping after local network change emits both in causal order.
	notify(path, Change{LocalNetworkChanged: true, NetworkGenerationID: 5})
	notify(path, Change{LocalMappingReady: true, NetworkGenerationID: 5})
	h.native.flushSessionControls(context.Background(), session, send)
	if len(sent) != 6 || sent[4].Kind != protocolsession.PeerPathNetworkChanged || sent[5].Kind != protocolsession.PeerPathMappingReady {
		t.Fatalf("local network change + same-generation mapping sent = %+v", sent)
	}
	// Incoming remote network notice must not drop an unread local mapping ready.
	notify(path, Change{LocalMappingReady: true, NetworkGenerationID: 5})
	notify(path, Change{RemoteNetworkChanged: true})
	h.native.flushSessionControls(context.Background(), session, send)
	if len(sent) != 7 || sent[6].Kind != protocolsession.PeerPathMappingReady {
		t.Fatalf("local mapping + remote network change sent = %+v", sent)
	}
	notify(path, Change{LocalMappingReady: true})
	notify(path, Change{LocalNetworkChanged: true, NetworkGenerationID: 6})
	h.native.flushSessionControls(context.Background(), session, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	h.native.RunSession(ctx, session, send)
	h.native.SetAdmitted(session, v2signal.PeerPathID{255}, true)
	if h.native.Retired(session, pathID) {
		t.Fatal("live path retired")
	}
	if _, ok := h.native.ApplyControl(session, controlBytes(t, 1, protocolsession.PeerPathRevoke, 0)); !ok {
		t.Fatal("revoke")
	}
	if !h.native.Retired(session, pathID) {
		t.Fatal("retirement lost")
	}
	if _, ok := h.native.ApplyControl(session, controlBytes(t, 2, protocolsession.PeerPathDemand, ControlLifetime)); ok {
		t.Fatal("revoked path resurrected")
	}
}

type countingNetworkSource struct {
	mu      sync.Mutex
	calls   atomic.Int64
	state   networkstate.State
	err     error
	entered chan struct{}
	block   chan struct{}
}

func (s *countingNetworkSource) Snapshot(ctx context.Context) (networkstate.State, error) {
	s.calls.Add(1)
	if err := ctx.Err(); err != nil {
		return networkstate.State{}, err
	}
	s.mu.Lock()
	entered, block := s.entered, s.block
	s.mu.Unlock()
	if entered != nil {
		select {
		case entered <- struct{}{}:
		default:
		}
	}
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return networkstate.State{}, ctx.Err()
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state, s.err
}

func TestRunSessionSharesWatcherAndPublishesNetworkChangesImmediately(t *testing.T) {
	now := time.Unix(500, 0)
	var clockMu sync.Mutex
	clock := func() time.Time { clockMu.Lock(); defer clockMu.Unlock(); return now }
	advance := func(d time.Duration) { clockMu.Lock(); now = now.Add(d); clockMu.Unlock() }

	source := &countingNetworkSource{state: networkstate.State{Addresses: []networkstate.Address{{IP: netip.MustParseAddr("192.0.2.1"), InterfaceIndex: 1}}}}
	watcher := networkstate.NewWatcher(networkstate.WatcherConfig{Source: source, Debounce: time.Nanosecond, Interval: time.Hour, Now: clock})
	defer watcher.Close()

	native := newTestConnectivity(t, Config{Monitor: watcher, Now: clock, Reachability: reachability.New(reachability.Config{Now: clock})})
	defer native.Close(context.Background())

	const sessions = 4
	ctx, cancel := context.WithCancel(context.Background())
	sent := make([]chan protocolsession.PeerPathControl, sessions)
	var wg sync.WaitGroup
	for i := range sessions {
		session := [16]byte{byte(i + 1)}
		pathID := v2signal.PeerPathID{byte(i + 10)}
		if _, err := native.SetDemand(session, pathID, true, false); err != nil {
			t.Fatal(err)
		}
		ch := make(chan protocolsession.PeerPathControl, 4)
		sent[i] = ch
		wg.Go(func() {
			native.RunSession(ctx, session, func(_ context.Context, body []byte) error {
				control, err := protocolsession.DecodePeerPathControl(body)
				if err == nil {
					ch <- control
				}
				return err
			})
		})
	}
	// Wait until the shared watcher establishes baseline generation 1, then ensure
	// repeated Maintain calls reuse the cached snapshot without extra OS queries.
	if _, err := watcher.Snapshot(context.Background()); err != nil {
		t.Fatal(err)
	}
	for range 8 {
		native.Maintain(context.Background())
	}
	if calls := source.calls.Load(); calls != 1 {
		t.Fatalf("shared watcher polls across %d sessions = %d, want 1", sessions, calls)
	}

	source.mu.Lock()
	source.state.ResumeSequence++
	source.mu.Unlock()
	if _, _, err := watcher.Step(context.Background()); err != nil {
		t.Fatal(err)
	}
	advance(time.Millisecond)
	if _, changed, err := watcher.Step(context.Background()); err != nil || !changed {
		t.Fatalf("network change step = (%t, %v)", changed, err)
	}
	for i, ch := range sent {
		select {
		case control := <-ch:
			if control.Kind != protocolsession.PeerPathNetworkChanged {
				t.Fatalf("session %d control = %+v", i, control)
			}
		case <-time.After(time.Second):
			t.Fatalf("session %d did not immediately emit network change", i)
		}
	}
	cancel()
	wg.Wait()
}

func TestRetainMaintenanceSyncsMissedNetworkGenerationOnSubscribe(t *testing.T) {
	now := time.Unix(600, 0)
	var clockMu sync.Mutex
	clock := func() time.Time { clockMu.Lock(); defer clockMu.Unlock(); return now }
	advance := func(d time.Duration) { clockMu.Lock(); now = now.Add(d); clockMu.Unlock() }

	source := &countingNetworkSource{state: networkstate.State{Addresses: []networkstate.Address{{IP: netip.MustParseAddr("192.0.2.1"), InterfaceIndex: 1}}}}
	watcher := networkstate.NewWatcher(networkstate.WatcherConfig{Source: source, Debounce: time.Nanosecond, Interval: time.Hour, Now: clock})
	defer watcher.Close()

	if snap, err := watcher.Snapshot(context.Background()); err != nil || snap.GenerationID() != 1 {
		t.Fatalf("baseline snapshot = (%d, %v)", snap.GenerationID(), err)
	}

	native := newTestConnectivity(t, Config{Monitor: watcher, Now: clock, Reachability: reachability.New(reachability.Config{Now: clock})})
	defer native.Close(context.Background())

	session := [16]byte{7}
	pathID := v2signal.PeerPathID{8}
	// Use content=false with no lease so MaintenanceInterval ticks would not
	// invoke Maintain; catching up must come from post-subscribe snapshot sync.
	changes, err := native.SetDemand(session, pathID, false, false)
	if err != nil {
		t.Fatal(err)
	}

	// Cold-start RetainMaintenance adopts baseline generation 1 without emitting
	// a spurious network-change notice.
	releaseBaseline := native.RetainMaintenance()
	deadline := time.Now().Add(250 * time.Millisecond)
	for native.NetworkGeneration() != 1 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if got := native.NetworkGeneration(); got != 1 {
		releaseBaseline()
		t.Fatalf("baseline generation = %d, want 1", got)
	}
	releaseBaseline()
	select {
	case change := <-changes:
		t.Fatalf("cold-start baseline emitted unexpected change: %+v", change)
	default:
	}

	// Advance the shared watcher while no maintainer is subscribed, then retain
	// maintenance again and verify the missed transition is delivered immediately.
	source.mu.Lock()
	source.state.ResumeSequence++
	source.mu.Unlock()
	if _, _, err := watcher.Step(context.Background()); err != nil {
		t.Fatal(err)
	}
	advance(time.Millisecond)
	if snap, changed, err := watcher.Step(context.Background()); err != nil || !changed || snap.GenerationID() != 2 {
		t.Fatalf("network change step = (%d, %t, %v)", snap.GenerationID(), changed, err)
	}

	release := native.RetainMaintenance()
	defer release()
	select {
	case change := <-changes:
		if change.NetworkGenerationID != 2 {
			t.Fatalf("caught-up change = %+v, want generation 2", change)
		}
	case <-time.After(250 * time.Millisecond):
		t.Fatalf("RetainMaintenance did not immediately sync missed generation 2 (current=%d)", native.NetworkGeneration())
	}
}
func TestOwnerCloseJoinsGenerationCleanup(t *testing.T) {
	h := newHarness(t)
	_, _ = h.native.NewPeerConnection(context.Background(), request(1))
	if err := h.native.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	automatic := newTestConnectivity(t, Config{Monitor: h.monitor, Now: func() time.Time { return h.now }, Pool: h.native.config.Pool, Connect: func(pion.Configuration, pionpeer.AttemptConfig) (*pionpeer.Connection, error) {
		return nil, context.Canceled
	}})
	_, _ = automatic.NewPeerConnection(context.Background(), request(1))
	h.monitor.state.ResumeSequence++
	_, _ = automatic.NewPeerConnection(context.Background(), request(2))
	if err := automatic.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	defaults := newTestConnectivity(t, Config{})
	if err := defaults.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestPrepareAttemptCancelsWhileSharedWatcherSampleBlocks(t *testing.T) {
	now := time.Unix(700, 0)
	clock := func() time.Time { return now }
	block := make(chan struct{})
	source := &countingNetworkSource{
		state:   networkstate.State{Addresses: []networkstate.Address{{IP: netip.MustParseAddr("192.0.2.1"), InterfaceIndex: 1}}},
		entered: make(chan struct{}, 1),
		block:   block,
	}
	watcher := networkstate.NewWatcher(networkstate.WatcherConfig{Source: source, Debounce: time.Nanosecond, Interval: time.Hour, Now: clock})
	defer watcher.Close()

	native := newTestConnectivity(t, Config{Monitor: watcher, Now: clock, Reachability: reachability.New(reachability.Config{Now: clock})})
	defer native.Close(context.Background())

	leaderDone := make(chan error, 1)
	go func() {
		prepared, err := native.PrepareAttempt(context.Background(), request(1))
		if prepared != nil {
			prepared.Close()
		}
		leaderDone <- err
	}()
	<-source.entered

	waiterCtx, cancelWaiter := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancelWaiter()
	waiterDone := make(chan error, 1)
	go func() {
		prepared, err := native.PrepareAttempt(waiterCtx, request(2))
		if prepared != nil {
			prepared.Close()
		}
		waiterDone <- err
	}()

	select {
	case err := <-waiterDone:
		if !errors.Is(err, context.DeadlineExceeded) {
			close(block)
			<-leaderDone
			t.Fatalf("second PrepareAttempt err = %v, want DeadlineExceeded", err)
		}
	case <-time.After(time.Second):
		close(block)
		<-leaderDone
		t.Fatal("second PrepareAttempt blocked past deadline while shared sample was stuck")
	}

	close(block)
	if err := <-leaderDone; err != nil {
		t.Fatalf("first PrepareAttempt err = %v", err)
	}
	if calls := source.calls.Load(); calls != 1 {
		t.Fatalf("source calls = %d, want 1", calls)
	}
}

func TestPrepareAttemptSharesColdStartSamplingErrorWithoutSerializing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		now := time.Unix(750, 0)
		clock := func() time.Time { return now }
		sampleErr := errors.New("adapter enumeration unavailable")
		block := make(chan struct{})
		source := &countingNetworkSource{
			err:     sampleErr,
			entered: make(chan struct{}, 2),
			block:   block,
		}
		watcher := networkstate.NewWatcher(networkstate.WatcherConfig{Source: source, Debounce: time.Nanosecond, Interval: time.Hour, Now: clock})
		defer watcher.Close()

		native := newTestConnectivity(t, Config{Monitor: watcher, Now: clock, Reachability: reachability.New(reachability.Config{Now: clock})})
		defer native.Close(context.Background())

		leaderDone := make(chan error, 1)
		go func() {
			prepared, err := native.PrepareAttempt(context.Background(), request(1))
			if prepared != nil {
				prepared.Close()
			}
			leaderDone <- err
		}()
		<-source.entered

		const waiters = 4
		waiterErrs := make([]chan error, waiters)
		for i := range waiters {
			waiterErrs[i] = make(chan error, 1)
			go func(idx int) {
				prepared, err := native.PrepareAttempt(t.Context(), request(uint64(idx+2)))
				if prepared != nil {
					prepared.Close()
				}
				waiterErrs[idx] <- err
			}(i)
		}
		synctest.Wait()

		source.mu.Lock()
		source.block = nil
		source.mu.Unlock()
		close(block)

		if err := <-leaderDone; !errors.Is(err, sampleErr) {
			t.Fatalf("leader PrepareAttempt err = %v, want %v", err, sampleErr)
		}
		for i, ch := range waiterErrs {
			if err := <-ch; !errors.Is(err, sampleErr) {
				t.Fatalf("waiter %d PrepareAttempt err = %v, want %v", i, err, sampleErr)
			}
		}
		if calls := source.calls.Load(); calls != 1 {
			t.Fatalf("cold-start failing PrepareAttempt calls = %d, want 1", calls)
		}
	})
}

func TestPrepareAttemptReusesNewerColdStartSample(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		base := time.Unix(760, 0)
		var ticks atomic.Int64
		clock := func() time.Time {
			return base.Add(time.Duration(ticks.Add(1)) * time.Millisecond)
		}
		block := make(chan struct{})
		source := &countingNetworkSource{
			state:   networkstate.State{Addresses: []networkstate.Address{{IP: netip.MustParseAddr("192.0.2.1"), InterfaceIndex: 1}}},
			entered: make(chan struct{}, 2),
			block:   block,
		}
		watcher := networkstate.NewWatcher(networkstate.WatcherConfig{
			Source:   source,
			Debounce: time.Nanosecond,
			Interval: time.Hour,
			Now:      clock,
		})
		defer watcher.Close()

		native := newTestConnectivity(t, Config{
			Monitor:      watcher,
			Now:          clock,
			Reachability: reachability.New(reachability.Config{Now: clock}),
		})
		defer native.Close(context.Background())

		leaderDone := make(chan error, 1)
		go func() {
			_, _, err := watcher.Poll(context.Background(), base.Add(50*time.Millisecond))
			leaderDone <- err
		}()
		<-source.entered

		waiterDone := make(chan error, 1)
		go func() {
			prepared, err := native.PrepareAttempt(t.Context(), request(1))
			if prepared != nil {
				prepared.Close()
			}
			waiterDone <- err
		}()
		synctest.Wait()

		source.mu.Lock()
		source.block = nil
		source.mu.Unlock()
		close(block)

		if err := <-leaderDone; err != nil {
			t.Fatalf("leader Poll err = %v", err)
		}
		if err := <-waiterDone; err != nil {
			t.Fatalf("PrepareAttempt err = %v", err)
		}
		if calls := source.calls.Load(); calls != 1 {
			t.Fatalf("cold-start PrepareAttempt calls = %d, want 1", calls)
		}
		if gen := native.NetworkGeneration(); gen != 1 {
			t.Fatalf("native generation = %d, want 1", gen)
		}

		// Subsequent preparation after the clock catches up reuses the cached baseline.
		ticks.Store(100)
		prepared, err := native.PrepareAttempt(t.Context(), request(2))
		if err != nil {
			t.Fatalf("second PrepareAttempt err = %v", err)
		}
		prepared.Close()
		if calls := source.calls.Load(); calls != 1 {
			t.Fatalf("cached PrepareAttempt calls = %d, want 1", calls)
		}
	})
}

type blockingGateway struct {
	entered  chan struct{}
	canceled chan error
	release  chan struct{}
	enter    sync.Once
	unblock  sync.Once
}

func newBlockingGateway() *blockingGateway {
	return &blockingGateway{
		entered:  make(chan struct{}),
		canceled: make(chan error, 1),
		release:  make(chan struct{}),
	}
}

func (g *blockingGateway) unblockAll() { g.unblock.Do(func() { close(g.release) }) }

func (g *blockingGateway) Create(ctx context.Context, _ reachability.Request) reachability.LeaseResult {
	g.enter.Do(func() { close(g.entered) })
	<-ctx.Done()
	select {
	case g.canceled <- ctx.Err():
	default:
	}
	<-g.release
	return reachability.Failed(ctx.Err())
}

func (g *blockingGateway) Renew(ctx context.Context, request reachability.Request, _ reachability.Lease) reachability.LeaseResult {
	return g.Create(ctx, request)
}

func (g *blockingGateway) Delete(context.Context, reachability.Request, reachability.Lease) error {
	return nil
}

func TestNetworkChangeCancelsInFlightAttemptWhileGatewayReconcileBlocks(t *testing.T) {
	now := time.Unix(700, 0)
	var clockMu sync.Mutex
	clock := func() time.Time { clockMu.Lock(); defer clockMu.Unlock(); return now }
	advance := func(d time.Duration) { clockMu.Lock(); now = now.Add(d); clockMu.Unlock() }

	source := &countingNetworkSource{state: networkstate.State{
		Addresses: []networkstate.Address{{IP: netip.MustParseAddr("192.0.2.1"), InterfaceIndex: 1}},
	}}
	watcher := networkstate.NewWatcher(networkstate.WatcherConfig{
		Source: source, Debounce: time.Nanosecond, Interval: time.Hour, Now: clock,
	})
	defer watcher.Close()
	if snap, err := watcher.Snapshot(context.Background()); err != nil || snap.GenerationID() != 1 {
		t.Fatalf("baseline snapshot = (%d, %v)", snap.GenerationID(), err)
	}

	gw := newBlockingGateway()
	defer gw.unblockAll()
	authority := reachability.New(reachability.Config{
		Now:              clock,
		OperationTimeout: reachability.DefaultOperationTimeout,
		Gateways:         []reachability.Gateway{gw},
	})
	sockets := testSocketAuthority(t, 0)
	defer func() { _ = sockets.Close() }()
	native := newTestConnectivity(t, Config{
		Monitor:      watcher,
		Sockets:      sockets,
		Now:          clock,
		Reachability: authority,
		Connect: func(pion.Configuration, pionpeer.AttemptConfig) (*pionpeer.Connection, error) {
			return nil, errors.New("capture")
		},
	})
	defer func() {
		gw.unblockAll()
		_ = native.Close(context.Background())
	}()

	req1 := request(1)
	if _, err := native.SetDemand(req1.ProtocolSessionID, req1.Binding.PeerPathID, true, false); err != nil {
		t.Fatal(err)
	}
	// Install the generation-1 socket lease on the path, then seed reachability
	// head-start and keep a generation-1 attempt active for cancellation checks.
	_, _ = native.NewPeerConnection(context.Background(), req1)
	native.Maintain(context.Background())
	advance(reachability.DefaultHeadStart + time.Millisecond)

	attempt, err := native.PrepareAttempt(context.Background(), request(2))
	if err != nil {
		t.Fatal(err)
	}
	defer attempt.Close()

	ctx, cancel := context.WithCancel(context.Background())
	sent := make(chan protocolsession.PeerPathControl, 4)
	var sessionWG sync.WaitGroup
	sessionWG.Go(func() {
		native.RunSession(ctx, req1.ProtocolSessionID, func(_ context.Context, body []byte) error {
			control, decodeErr := protocolsession.DecodePeerPathControl(body)
			if decodeErr == nil {
				sent <- control
			}
			return decodeErr
		})
	})
	defer func() {
		cancel()
		gw.unblockAll()
		sessionWG.Wait()
	}()

	// Trigger gateway reconciliation immediately without waiting for the 1s tick.
	native.mu.Lock()
	native.wakeMaintenance()
	native.mu.Unlock()

	select {
	case <-gw.entered:
	case <-time.After(time.Second):
		t.Fatal("gateway reconcile did not enter blocking Create")
	}

	// Publish generation 2 while gateway.Create is still held open before release.
	source.mu.Lock()
	source.state.ResumeSequence++
	source.mu.Unlock()
	if _, _, err := watcher.Step(context.Background()); err != nil {
		t.Fatal(err)
	}
	advance(time.Millisecond)
	if snap, changed, err := watcher.Step(context.Background()); err != nil || !changed || snap.GenerationID() != 2 {
		t.Fatalf("network change step = (%d, %t, %v)", snap.GenerationID(), changed, err)
	}

	// All assertions below must complete while gateway.Create is still blocked on
	// gw.release, proving maintenance does not wait for the 2s OperationTimeout.
	select {
	case <-attempt.ctx.Done():
	case <-time.After(500 * time.Millisecond):
		t.Fatal("old ICE attempt was delayed behind blocked gateway reconcile")
	}
	select {
	case err := <-gw.canceled:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("gateway cancel err = %v, want context.Canceled", err)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("blocked gateway operation was not canceled immediately by authority retirement")
	}
	select {
	case control := <-sent:
		if control.Kind != protocolsession.PeerPathNetworkChanged {
			t.Fatalf("emitted control = %+v, want PeerPathNetworkChanged", control)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("session control notice was delayed behind blocked gateway reconcile")
	}

	gw.unblockAll()
}

func TestRetainMaintenanceReconcilesMappingAsynchronously(t *testing.T) {
	now := time.Unix(800, 0)
	var clockMu sync.Mutex
	clock := func() time.Time { clockMu.Lock(); defer clockMu.Unlock(); return now }
	advance := func(d time.Duration) { clockMu.Lock(); now = now.Add(d); clockMu.Unlock() }

	source := &countingNetworkSource{state: networkstate.State{
		Addresses: []networkstate.Address{{IP: netip.MustParseAddr("192.0.2.1"), InterfaceIndex: 1}},
	}}
	watcher := networkstate.NewWatcher(networkstate.WatcherConfig{
		Source: source, Debounce: time.Nanosecond, Interval: time.Hour, Now: clock,
	})
	defer watcher.Close()
	if _, err := watcher.Snapshot(context.Background()); err != nil {
		t.Fatal(err)
	}

	gw := &mappedGateway{}
	sockets := testSocketAuthority(t, 0)
	defer func() { _ = sockets.Close() }()
	native := newTestConnectivity(t, Config{
		Monitor:      watcher,
		Sockets:      sockets,
		Now:          clock,
		Reachability: reachability.New(reachability.Config{Now: clock, Gateways: []reachability.Gateway{gw}}),
		Connect: func(pion.Configuration, pionpeer.AttemptConfig) (*pionpeer.Connection, error) {
			return nil, errors.New("capture")
		},
	})
	defer func() { _ = native.Close(context.Background()) }()

	req := request(1)
	changes, err := native.SetDemand(req.ProtocolSessionID, req.Binding.PeerPathID, true, false)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = native.NewPeerConnection(context.Background(), req)
	native.Maintain(context.Background())
	advance(reachability.DefaultHeadStart + time.Millisecond)

	release := native.RetainMaintenance()
	defer release()
	native.mu.Lock()
	native.wakeMaintenance()
	native.mu.Unlock()

	select {
	case change := <-changes:
		if !change.LocalMappingReady || change.NetworkGenerationID != 1 {
			t.Fatalf("mapping change = %+v, want LocalMappingReady on generation 1", change)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("async reconciler did not publish MappingReady")
	}
}

type failingCloseListener struct {
	net.Listener
	address  *net.TCPAddr
	closeErr error
}

func (l failingCloseListener) Addr() net.Addr { return l.address }

func (l failingCloseListener) Close() error {
	_ = l.Listener.Close()
	return l.closeErr
}

func TestCloseIgnoresExpiredCallerContextAndReportsSocketCloseFailure(t *testing.T) {
	t.Run("expired or nil context returns nil when local sockets close cleanly", func(t *testing.T) {
		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()
		expiredCtx, expire := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer expire()

		for _, tc := range []struct {
			name string
			ctx  context.Context
		}{
			{name: "canceled", ctx: canceledCtx},
			{name: "deadline exceeded", ctx: expiredCtx},
			{name: "nil context", ctx: nil},
		} {
			t.Run(tc.name, func(t *testing.T) {
				h := newHarness(t)
				_, _ = h.native.NewPeerConnection(context.Background(), request(1))
				if err := h.native.Close(tc.ctx); err != nil {
					t.Fatalf("Close(%s) = %v, want nil after clean local teardown", tc.name, err)
				}
			})
		}
	})

	t.Run("local socket close failure still surfaces without ctx.Err", func(t *testing.T) {
		socketCloseErr := errors.New("tcp mux listener close failed")
		sockets := socketauthority.New(socketauthority.Config{
			ListenPacket: func(_, address string) (net.PacketConn, error) {
				requested, err := netip.ParseAddrPort(address)
				if err != nil {
					return nil, err
				}
				conn, err := net.ListenPacket("udp4", "127.0.0.1:0")
				if err != nil {
					return nil, err
				}
				port := conn.LocalAddr().(*net.UDPAddr).AddrPort().Port()
				return addressedPacket{
					PacketConn: conn,
					address:    net.UDPAddrFromAddrPort(netip.AddrPortFrom(requested.Addr().Unmap(), port)),
				}, nil
			},
			ListenTCP: func(_, address string) (net.Listener, error) {
				requested, err := netip.ParseAddrPort(address)
				if err != nil {
					return nil, err
				}
				listener, err := net.Listen("tcp4", "127.0.0.1:0")
				if err != nil {
					return nil, err
				}
				port := listener.Addr().(*net.TCPAddr).AddrPort().Port()
				return failingCloseListener{
					Listener: listener,
					address:  net.TCPAddrFromAddrPort(netip.AddrPortFrom(requested.Addr().Unmap(), port)),
					closeErr: socketCloseErr,
				}, nil
			},
		})
		now := time.Unix(800, 0)
		clock := func() time.Time { return now }
		source := &countingNetworkSource{state: networkstate.State{
			Addresses: []networkstate.Address{{IP: netip.MustParseAddr("192.0.2.1"), InterfaceIndex: 1}},
		}}
		watcher := networkstate.NewWatcher(networkstate.WatcherConfig{Source: source, Debounce: time.Nanosecond, Interval: time.Hour, Now: clock})
		defer watcher.Close()
		native := newTestConnectivity(t, Config{
			Monitor: watcher,
			Sockets: sockets,
			Now:     clock,
			Connect: func(pion.Configuration, pionpeer.AttemptConfig) (*pionpeer.Connection, error) {
				return nil, context.Canceled
			},
		})
		lease, err := sockets.Acquire([16]byte{1}, 1, [16]byte{2}, []netip.Addr{netip.MustParseAddr("192.0.2.1")})
		if err != nil {
			t.Fatal(err)
		}
		if err := lease.PrepareTCP(); err != nil {
			t.Fatal(err)
		}

		expiredCtx, expire := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer expire()
		err = native.Close(expiredCtx)
		if !errors.Is(err, socketCloseErr) || errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Close() = %v, want socket close error without DeadlineExceeded", err)
		}
	})
}
