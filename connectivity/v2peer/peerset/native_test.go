package peerset

import (
	"context"
	"net/netip"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/connectivity/nativepeer"
	"github.com/windshare/windshare/connectivity/networkstate"
	"github.com/windshare/windshare/connectivity/reachability"
	"github.com/windshare/windshare/connectivity/v2peer"
	"github.com/windshare/windshare/connectivity/v2signal"
	"github.com/windshare/windshare/core/session"
	"github.com/windshare/windshare/core/session/protocolsession"
	receiversession "github.com/windshare/windshare/core/session/receiversession"
	transferlanes "github.com/windshare/windshare/core/transfer/lanes"
)

type hintFlags struct {
	localMapping  bool
	remoteMapping bool
	localNetwork  bool
	remoteNetwork bool
}

func (h hintFlags) mappingReady() bool   { return h.localMapping || h.remoteMapping }
func (h hintFlags) networkChanged() bool { return h.localNetwork || h.remoteNetwork }
func (h hintFlags) any() bool            { return h.mappingReady() || h.networkChanged() }

func hintFlagsOf(h connectivityHints) hintFlags {
	return hintFlags{
		localMapping:  h.localMapping.pending(),
		remoteMapping: h.remoteMapping.pending(),
		localNetwork:  h.localNetwork.pending(),
		remoteNetwork: h.networkOpportunity.pending(),
	}
}

func pendingHints(p *Path) hintFlags {
	p.mu.Lock()
	defer p.mu.Unlock()
	return hintFlagsOf(p.hints)
}

func takePendingHints(p *Path) hintFlags {
	p.mu.Lock()
	defer p.mu.Unlock()
	flags := hintFlagsOf(p.hints)
	p.hints.clear()
	return flags
}

type fakeNetwork struct{}

func (fakeNetwork) Snapshot(context.Context) (networkstate.State, error) {
	return networkstate.State{Addresses: []networkstate.Address{{IP: netip.MustParseAddr("192.0.2.1"), InterfaceIndex: 1}}}, nil
}

type fakePathControls struct {
	mu          sync.Mutex
	handler     func(context.Context, []byte) error
	onSend      func(protocolsession.PeerPathControl)
	bindCalls   int
	detachCalls int
	sent        chan []byte
}

func (c *fakePathControls) SetPeerPathControlHandler(handler func(context.Context, []byte) error) {
	c.mu.Lock()
	c.handler = handler
	if handler != nil {
		c.bindCalls++
	} else {
		c.detachCalls++
	}
	c.mu.Unlock()
}
func (c *fakePathControls) SendPeerPathControl(_ context.Context, body []byte) error {
	c.sent <- append([]byte(nil), body...)
	c.mu.Lock()
	onSend := c.onSend
	c.mu.Unlock()
	if onSend != nil {
		if control, err := protocolsession.DecodePeerPathControl(body); err == nil {
			onSend(control)
		}
	}
	return nil
}
func (c *fakePathControls) receive(body []byte) error {
	c.mu.Lock()
	handler := c.handler
	c.mu.Unlock()
	return handler(context.Background(), body)
}
func (c *fakePathControls) counts() (binds, detaches int, attached bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.bindCalls, c.detachCalls, c.handler != nil
}

type fakeReceiverLanes struct {
	*fakePathControls
	sessionID protocolsession.ProtocolSessionID
}

func (l *fakeReceiverLanes) ProtocolSessionID() protocolsession.ProtocolSessionID { return l.sessionID }
func (l *fakeReceiverLanes) RequestLane(ctx context.Context, _ uint32) (protocolsession.LaneGrant, error) {
	<-ctx.Done()
	return protocolsession.LaneGrant{}, ctx.Err()
}
func (l *fakeReceiverLanes) AttachLane(ctx context.Context, _ protocolsession.LaneGrant, _ protocolsession.FrameChannel, _ transferlanes.Route) (receiversession.LaneAdmissionResult, error) {
	<-ctx.Done()
	return receiversession.LaneAdmissionResult{}, ctx.Err()
}
func (*fakeReceiverLanes) LaneSet() *transferlanes.Set          { return nil }
func (*fakeReceiverLanes) DetachLane(session.LaneIdentity) bool { return false }
func (*fakeReceiverLanes) UsableLaneDone(session.LaneIdentity) (<-chan struct{}, bool) {
	return nil, false
}

type blockingReceiverSignaling struct{}

func (blockingReceiverSignaling) OpenPeerOperation(ctx context.Context, _ v2peer.ReceiverSignalingOperationBinding, _ []byte) (v2peer.ReceiverSignalingOperation, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestAuthenticatedPathControlsWakeOnlyTheExistingOwnerAndRevokeRetires(t *testing.T) {
	clock := newClock()
	native := newTestNative(t, nativepeer.Config{Monitor: networkstate.NewMonitor(fakeNetwork{}, time.Nanosecond), Now: clock.Now, Reachability: reachability.New(reachability.Config{Now: clock.Now})})
	defer native.Close(context.Background())
	controls := &fakePathControls{sent: make(chan []byte, 32)}
	owner, _ := newTestPeerSet(t, Config{Clock: clock})
	ctx, cancel := context.WithCancel(context.Background())
	path := &Path{owner: owner, config: PathConfig{Native: native, Controls: controls}, key: pathKey{path: v2signal.PeerPathID{1}}, ctx: ctx, cancel: cancel, demand: ContentDemand, resourceActive: true,
		wake: make(chan struct{}, 1), resourceChanges: make(chan struct{}, 1)}
	owner.paths[path.key] = path
	owner.bindPeerPathControls(path.key.session, controls)
	done := make(chan struct{})
	go path.maintainResources(ctx, done)
	first := receive(t, controls.sent)
	control, err := protocolsession.DecodePeerPathControl(first)
	if err != nil || control.Kind != protocolsession.PeerPathDemand || control.HoldFor != nativepeer.ControlLifetime {
		t.Fatal(control, err)
	}
	if binds, detaches, attached := controls.counts(); binds != 1 || detaches != 0 || !attached {
		t.Fatalf("unexpected control handler counts: binds=%d detaches=%d attached=%v", binds, detaches, attached)
	}
	receive(t, clock.timers)
	if err := controls.receive([]byte{0xff}); err != nil {
		t.Fatal(err)
	}
	unknownDemand, err := protocolsession.EncodePeerPathControl(protocolsession.PeerPathControl{
		PeerPathID: [16]byte{9}, NetworkGenerationID: [16]byte{2}, ControlSequence: 1,
		Kind: protocolsession.PeerPathDemand, ValidFor: time.Minute, HoldFor: time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := controls.receive(unknownDemand); err != nil {
		t.Fatal(err)
	}
	select {
	case <-path.wake:
		t.Fatal("unknown path control woke existing owner")
	default:
	}
	for i, kind := range []protocolsession.PeerPathControlKind{protocolsession.PeerPathMappingReady, protocolsession.PeerPathNetworkChanged, protocolsession.PeerPathRevoke} {
		control := protocolsession.PeerPathControl{PeerPathID: [16]byte{1}, NetworkGenerationID: [16]byte{2}, ControlSequence: uint64(i + 1), Kind: kind}
		if kind != protocolsession.PeerPathRevoke {
			control.ValidFor = time.Minute
		}
		body, err := protocolsession.EncodePeerPathControl(control)
		if err != nil {
			t.Fatal(err)
		}
		if err := controls.receive(body); err != nil {
			t.Fatal(err)
		}
		receive(t, path.wake)
		switch kind {
		case protocolsession.PeerPathMappingReady:
			if hints := takePendingHints(path); !hints.mappingReady() || hints.networkChanged() {
				t.Fatalf("unexpected mapping-ready hints: %+v", hints)
			}
		case protocolsession.PeerPathNetworkChanged:
			if hints := takePendingHints(path); !hints.remoteNetwork || hints.mappingReady() || hints.localNetwork {
				t.Fatalf("unexpected remote-network-changed hints: %+v", hints)
			}
		case protocolsession.PeerPathRevoke:
			path.mu.Lock()
			retired := path.retired
			replacedGen := path.replacedGeneration
			path.mu.Unlock()
			if !retired {
				t.Fatal("authenticated revoke lost")
			}
			if replacedGen != 0 {
				t.Fatalf("authenticated revoke mutated replacedGeneration: %d", replacedGen)
			}
		}
	}
	path.mu.Lock()
	retired := path.retired
	path.mu.Unlock()
	if !retired {
		t.Fatal("authenticated revoke lost")
	}
	cancel()
	receive(t, done)
	for {
		select {
		case body := <-controls.sent:
			control, err := protocolsession.DecodePeerPathControl(body)
			if err != nil || control.Kind != protocolsession.PeerPathDemand {
				t.Fatal("remote control echoed", control, err)
			}
		default:
			return
		}
	}
}
func TestNativeMappingReservationFeedsFreshAttemptWithoutResettingUnitBudget(t *testing.T) {
	clock := newClock()
	owner, _ := newTestPeerSet(t, Config{Clock: clock})
	native := newTestNative(t, nativepeer.Config{Monitor: networkstate.NewMonitor(fakeNetwork{}, time.Nanosecond), Now: clock.Now, Reachability: reachability.New(reachability.Config{Now: clock.Now})})
	defer native.Close(context.Background())
	attempts := make(chan *fakeAttempt, 4)
	path, err := owner.Open(context.Background(), PathConfig{Demand: ContentDemand, Native: native, WavePolicy: WaveSinglePerNetwork, Content: newTestLaneOwner(), Start: func(context.Context, v2signal.Binding) (Attempt, error) {
		a := newAttempt()
		attempts <- a
		return a, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	first := receive(t, attempts)
	path.mu.Lock()
	path.hints.recordLocalMapping()
	path.mu.Unlock()
	first.Close()
	// Mapping readiness wakes the existing path without waiting out the retry
	// backoff, consumes the deferred reservation rather than charging a third
	// unit, and never creates an overlapping PC.
	second := receive(t, attempts)
	for draining := true; draining; {
		select {
		case timer := <-clock.timers:
			if timer.duration == time.Second {
				t.Fatalf("afterAttempt armed %s backoff despite pending mapping", timer.duration)
			}
		default:
			draining = false
		}
	}
	owner.config.Budget.mu.Lock()
	remaining := owner.config.Budget.attempts
	owner.config.Budget.mu.Unlock()
	if remaining != AttemptsPerWindow-2 {
		t.Fatalf("remaining attempt budget = %v, want %d (deferred reservation consumed by mapping retry)", remaining, AttemptsPerWindow-2)
	}
	second.admit()
	receive(t, path.Ready())
	path.mu.Lock()
	path.hints.recordLocalMapping()
	path.mu.Unlock()
	if err := path.SetDemand(NoDemand); err != nil {
		t.Fatal(err)
	}
	receive(t, path.Done())
	if !path.Result().Stopped {
		t.Fatal(path.Result())
	}
}

func TestReceiverSessionBindsPeerPathControlOnceAcrossParallelPaths(t *testing.T) {
	clock := newClock()
	native := newTestNative(t, nativepeer.Config{
		Monitor:      networkstate.NewMonitor(fakeNetwork{}, time.Nanosecond),
		Now:          clock.Now,
		Reachability: reachability.New(reachability.Config{Now: clock.Now}),
	})
	factory, err := v2peer.NewReceiverFactory(v2peer.ReceiverFactoryConfig{
		Native: native,
	})
	if err != nil {
		t.Fatal(err)
	}
	controls := &fakePathControls{sent: make(chan []byte, 32)}
	lanes := &fakeReceiverLanes{
		fakePathControls: controls,
		sessionID:        protocolsession.ProtocolSessionID{7},
	}
	session, err := OpenReceiverSession(t.Context(), Config{Clock: clock}, ReceiverConfig{
		Factory:   factory,
		Signaling: blockingReceiverSignaling{},
		Lanes:     lanes,
		Demand:    ContentDemand,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	// Session controls must be bound synchronously once on open.
	if binds, detaches, attached := controls.counts(); binds != 1 || detaches != 0 || !attached {
		t.Fatalf("after open: binds=%d detaches=%d attached=%v", binds, detaches, attached)
	}
	waitDemand := func(target v2signal.PeerPathID) {
		t.Helper()
		for {
			control, err := protocolsession.DecodePeerPathControl(receive(t, controls.sent))
			if err != nil {
				t.Fatal(err)
			}
			if control.Kind == protocolsession.PeerPathDemand && control.PeerPathID == [16]byte(target) {
				return
			}
		}
	}
	waitDemand(session.direct.key.path)

	second, err := session.owner.openDirect(session.ctx, session.config)
	if err != nil {
		t.Fatal(err)
	}
	session.watchPath(second)
	waitDemand(second.key.path)

	if binds, detaches, attached := controls.counts(); binds != 1 || detaches != 0 || !attached {
		t.Fatalf("after parallel path open: binds=%d detaches=%d attached=%v", binds, detaches, attached)
	}

	sendRevoke := func(target v2signal.PeerPathID, seq uint64) {
		t.Helper()
		body, err := protocolsession.EncodePeerPathControl(protocolsession.PeerPathControl{
			PeerPathID:          [16]byte(target),
			NetworkGenerationID: [16]byte{2},
			ControlSequence:     seq,
			Kind:                protocolsession.PeerPathRevoke,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := controls.receive(body); err != nil {
			t.Fatal(err)
		}
	}
	waitDone := func(done <-chan struct{}) {
		t.Helper()
		deadline := time.After(2 * time.Second)
		for {
			select {
			case <-done:
				return
			case timer := <-clock.timers:
				if timer.duration == time.Second {
					timer.fire(clock.Now())
				}
			case <-deadline:
				t.Fatal("path did not finish")
			}
		}
	}
	sendRevoke(second.key.path, 1)
	waitDone(second.Done())
	if second.Result().Cause != ErrPathTerminal {
		t.Fatalf("second path result = %+v, want ErrPathTerminal", second.Result())
	}
	select {
	case <-session.Done():
		t.Fatal("retiring optional path closed session while primary remained")
	default:
	}

	sendRevoke(session.direct.key.path, 1)
	waitDone(session.direct.Done())
	if session.direct.Result().Cause != ErrPathTerminal {
		t.Fatalf("primary path result = %+v, want ErrPathTerminal", session.direct.Result())
	}
	receive(t, session.Done())

	if binds, detaches, attached := controls.counts(); binds != 1 || detaches != 1 || attached {
		t.Fatalf("after close: binds=%d detaches=%d attached=%v", binds, detaches, attached)
	}
}

func TestHandleNativeChangeTreatsRetirementAsAbsorbing(t *testing.T) {
	clock := newClock()
	native := newTestNative(t, nativepeer.Config{
		Monitor:      networkstate.NewMonitor(fakeNetwork{}, time.Nanosecond),
		Now:          clock.Now,
		Reachability: reachability.New(reachability.Config{Now: clock.Now}),
	})
	defer native.Close(t.Context())
	owner, err := newTestPeerSet(t, Config{Clock: clock})
	if err != nil {
		t.Fatal(err)
	}
	controls := &fakePathControls{sent: make(chan []byte, 4)}
	path := &Path{
		owner:             owner,
		config:            PathConfig{Native: native, Controls: controls},
		key:               pathKey{session: protocolsession.ProtocolSessionID{3}, path: v2signal.PeerPathID{4}},
		ctx:               t.Context(),
		demand:            ContentDemand,
		resourceActive:    true,
		networkGeneration: 1,
		wake:              make(chan struct{}, 1),
		resourceChanges:   make(chan struct{}, 1),
	}

	// Baseline: an active path sends PeerPathMappingReady on current-generation local mapping.
	path.handleNativeChange(t.Context(), nativepeer.Change{
		LocalMappingReady:   true,
		NetworkGenerationID: 1,
	})
	receive(t, path.wake)
	gotControl, err := protocolsession.DecodePeerPathControl(receive(t, controls.sent))
	if err != nil || gotControl.Kind != protocolsession.PeerPathMappingReady {
		t.Fatalf("baseline control = (%+v, %v), want PeerPathMappingReady", gotControl, err)
	}
	takePendingHints(path)

	// Both the retiring event itself and any subsequent event after retirement
	// must wake the path without mutating hints/generations or emitting controls.
	for _, tc := range []struct {
		name   string
		change nativepeer.Change
	}{
		{
			name: "retiring event with coalesced fields",
			change: nativepeer.Change{
				Retired:              true,
				LocalNetworkChanged:  true,
				LocalMappingReady:    true,
				RemoteNetworkChanged: true,
				RemoteMappingReady:   true,
				NetworkGenerationID:  2,
			},
		},
		{
			name: "subsequent event after retirement",
			change: nativepeer.Change{
				LocalNetworkChanged:  true,
				LocalMappingReady:    true,
				RemoteNetworkChanged: true,
				RemoteMappingReady:   true,
				NetworkGenerationID:  3,
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path.handleNativeChange(t.Context(), tc.change)
			receive(t, path.wake)
			select {
			case body := <-controls.sent:
				t.Fatalf("retired path emitted control: %x", body)
			default:
			}
			path.mu.Lock()
			retired := path.retired
			hints := path.hints
			netGen := path.networkGeneration
			replacedGen := path.replacedGeneration
			path.mu.Unlock()
			if !retired {
				t.Fatal("path.retired = false, want true")
			}
			if hints.any() {
				t.Fatalf("retired path mutated hints: %+v", hints)
			}
			if netGen != 1 || replacedGen != 0 {
				t.Fatalf("retired path mutated generations: network=%d replaced=%d, want 1/0", netGen, replacedGen)
			}
		})
	}
}

func drainPeerPathDemands(t *testing.T, sent <-chan []byte) []protocolsession.PeerPathControl {
	t.Helper()
	var demands []protocolsession.PeerPathControl
	for len(sent) > 0 {
		control, err := protocolsession.DecodePeerPathControl(<-sent)
		if err != nil {
			t.Fatal(err)
		}
		if control.Kind == protocolsession.PeerPathDemand {
			demands = append(demands, control)
		}
	}
	return demands
}

func TestSetResourceActiveDeduplicatesRedundantDemandWhileResettingAdmittedDirect(t *testing.T) {
	t.Run("steady wave avoids redundant PeerPathDemand frames while active", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			native := newTestNative(t, nativepeer.Config{
				Monitor:      networkstate.NewMonitor(fakeNetwork{}, time.Nanosecond),
				Now:          time.Now,
				Reachability: reachability.New(reachability.Config{Now: time.Now}),
			})
			defer native.Close(context.Background())

			controls := &fakePathControls{sent: make(chan []byte, 32)}
			owner, err := newTestPeerSet(t, Config{})
			if err != nil {
				t.Fatal(err)
			}
			attempts := make(chan *fakeAttempt, 4)
			path, err := owner.Open(t.Context(), PathConfig{
				SessionID:  protocolsession.ProtocolSessionID{41},
				PeerPathID: v2signal.PeerPathID{41},
				Demand:     ContentDemand,
				Native:     native,
				Controls:   controls,
				Content:    newTestLaneOwner(),
				Start: func(context.Context, v2signal.Binding) (Attempt, error) {
					a := newAttempt()
					attempts <- a
					return a, nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer path.Close()

			// Startup emits exactly one active PeerPathDemand (optionally preceded by
			// one zero-hold frame if maintainResources sent before setResourceActive).
			synctest.Wait()
			first := receive(t, attempts)
			startup := drainPeerPathDemands(t, controls.sent)
			activeStartup := 0
			for _, control := range startup {
				if control.HoldFor == nativepeer.ControlLifetime {
					activeStartup++
				}
			}
			if activeStartup != 1 || startup[len(startup)-1].HoldFor != nativepeer.ControlLifetime {
				t.Fatalf("startup PeerPathDemand frames = %+v, want single trailing active demand", startup)
			}

			_ = first.Close()
			time.Sleep(time.Second)
			synctest.Wait()
			second := receive(t, attempts)

			_ = second.Close()
			time.Sleep(2 * time.Second)
			synctest.Wait()
			if len(attempts) != 0 {
				t.Fatalf("attempt 3 started before MappingOpportunityDelay: %d", len(attempts))
			}

			time.Sleep(MappingOpportunityDelay - 3*time.Second)
			synctest.Wait()
			third := receive(t, attempts)

			// No redundant PeerPathDemand should have been sent while resourceActive stayed true.
			if extra := drainPeerPathDemands(t, controls.sent); len(extra) != 0 {
				t.Fatalf("unexpected redundant control during active wave: %+v", extra)
			}

			// Attempt 3 consumed wave.deferred, so closing it flips resourceActive
			// true -> false and emits one zero-hold demand; entering waitNextWave
			// after the 3s backoff must deduplicate setResourceActive(false).
			_ = third.Close()
			synctest.Wait()
			postAttempt := drainPeerPathDemands(t, controls.sent)
			if len(postAttempt) != 1 || postAttempt[0].HoldFor != 0 {
				t.Fatalf("post-attempt3 demands = %+v, want single zero-hold PeerPathDemand", postAttempt)
			}

			time.Sleep(3 * time.Second)
			synctest.Wait()
			if extra := drainPeerPathDemands(t, controls.sent); len(extra) != 0 {
				t.Fatalf("waitNextWave emitted redundant demand: %+v", extra)
			}

			time.Sleep(nativepeer.ControlRefresh - 3*time.Second)
			synctest.Wait()
			refreshed := drainPeerPathDemands(t, controls.sent)
			if len(refreshed) != 1 || refreshed[0].HoldFor != 0 {
				t.Fatalf("post-wave refresh demands = %+v, want single zero-hold PeerPathDemand", refreshed)
			}
		})
	})

	t.Run("exiting admitted direct lane resets native direct=false without zero-hold demand", func(t *testing.T) {
		admittedOutcome := runStubReceiverAttemptOutcome(t, false)
		for idx, tc := range []struct {
			name    string
			trigger func(*testing.T, *Path, *supervisionLaneOwner, session.LaneIdentity)
		}{
			{
				name: "local switch",
				trigger: func(t *testing.T, path *Path, _ *supervisionLaneOwner, _ session.LaneIdentity) {
					path.handleNativeChange(t.Context(), nativepeer.Change{
						LocalNetworkChanged: true,
						NetworkGenerationID: 2,
					})
				},
			},
			{
				name: "lane lost",
				trigger: func(_ *testing.T, _ *Path, lanes *supervisionLaneOwner, lane session.LaneIdentity) {
					lanes.lose(lane)
				},
			},
			{
				name: "content stalled",
				trigger: func(t *testing.T, path *Path, _ *supervisionLaneOwner, lane session.LaneIdentity) {
					if !path.recoverContentGeneration(transferlanes.Identity(lane)) {
						t.Fatal("recoverContentGeneration did not trigger content_stalled recovery")
					}
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					sessionID := protocolsession.ProtocolSessionID{42, byte(idx)}
					pathID := v2signal.PeerPathID{42, byte(idx)}
					lanes := newSupervisionLaneOwner(t, sessionID)
					native := newTestNative(t, nativepeer.Config{
						Sockets:             supervisionSockets(),
						Monitor:             networkstate.NewMonitor(fakeNetwork{}, time.Nanosecond),
						Now:                 time.Now,
						Reachability:        reachability.New(reachability.Config{Now: time.Now}),
						ObservationCapacity: 32,
					})
					defer native.Close(context.Background())

					controls := &fakePathControls{sent: make(chan []byte, 32)}
					owner, err := newTestPeerSet(t, Config{})
					if err != nil {
						t.Fatal(err)
					}
					attempts := make(chan *fakeAttempt, 4)
					prepareEntered := make(chan struct{})
					releasePrepare := make(chan struct{})
					unblockPrepare := sync.OnceFunc(func() { close(releasePrepare) })
					defer unblockPrepare()

					prepareCalls := 0
					lane := session.LaneIdentity{ID: 82 + uint32(idx), Epoch: 1}
					path, err := owner.Open(t.Context(), PathConfig{
						SessionID:  sessionID,
						PeerPathID: pathID,
						Demand:     ContentDemand,
						Native:     native,
						Controls:   controls,
						Content:    lanes,
						Prepare: func(ctx context.Context, _ v2signal.Binding, _ time.Duration) (PreparedStarter, error) {
							prepareCalls++
							if prepareCalls == 1 {
								return PreparedStarter{
									Close: func() {},
									Start: func(ctx context.Context, binding v2signal.Binding) (Attempt, error) {
										// Keep the provider open past lane loss to exercise the
										// interval before physical close releases the ICE claim.
										if _, err := native.NewPeerConnection(ctx, nativepeer.AttemptRequest{
											ProtocolSessionID: [16]byte(sessionID), Binding: binding,
										}); err != nil {
											return nil, err
										}
										lanes.attach(lane)
										a := newSelfExitingAttempt(lane, admittedOutcome)
										_ = a.Close()
										return a, nil
									},
								}, nil
							}
							if prepareCalls == 2 {
								close(prepareEntered)
								select {
								case <-releasePrepare:
								case <-ctx.Done():
									return PreparedStarter{}, ctx.Err()
								}
							}
							return PreparedStarter{
								Close: func() {},
								Start: func(context.Context, v2signal.Binding) (Attempt, error) {
									a := newAttempt()
									attempts <- a
									return a, nil
								},
							}, nil
						},
					})
					if err != nil {
						t.Fatal(err)
					}
					defer path.Close()

					<-path.Ready()
					synctest.Wait()
					path.mu.Lock()
					path.networkGeneration = 1
					path.mu.Unlock()
					for len(controls.sent) > 0 {
						<-controls.sent
					}
					drainDemandChanged := func() []nativepeer.LifecycleFacts {
						var events []nativepeer.LifecycleFacts
						for {
							select {
							case obs := <-native.Observations():
								if obs.Lifecycle != nil && obs.Lifecycle.Kind == nativepeer.DemandChanged {
									events = append(events, *obs.Lifecycle)
								}
							default:
								return events
							}
						}
					}
					drainDemandChanged()

					tc.trigger(t, path, lanes, lane)
					<-prepareEntered
					synctest.Wait()

					// Before the recovery attempt reaches runWave's setResourceActive(true),
					// exiting admitted supervision must already have flipped native direct=false
					// while keeping mapping demand active (no Content=false or HoldFor=0 flicker).
					if !path.mappingDemand() {
						t.Fatal("mappingDemand() = false while recovery wave is preparing")
					}
					events := drainDemandChanged()
					if len(events) != 1 || !events[0].Content || events[0].Direct {
						t.Fatalf("DemandChanged after admitted exit = %+v, want 1 event (Content=true, Direct=false)", events)
					}
					sawActive := false
					for len(controls.sent) > 0 {
						control, err := protocolsession.DecodePeerPathControl(<-controls.sent)
						if err != nil {
							t.Fatal(err)
						}
						if control.Kind != protocolsession.PeerPathDemand {
							continue
						}
						if control.HoldFor == 0 {
							t.Fatalf("unexpected zero-hold PeerPathDemand on admitted exit: %+v", control)
						}
						if control.HoldFor == nativepeer.ControlLifetime {
							sawActive = true
						}
					}
					if !sawActive {
						t.Fatal("expected active PeerPathDemand refresh on admitted exit")
					}

					// Launching the recovery attempt must not emit a duplicate DemandChanged or PeerPathDemand.
					unblockPrepare()
					receive(t, attempts)
					synctest.Wait()
					if extra := drainDemandChanged(); len(extra) != 0 {
						t.Fatalf("unexpected duplicate DemandChanged on recovery start: %+v", extra)
					}
					for len(controls.sent) > 0 {
						control, err := protocolsession.DecodePeerPathControl(<-controls.sent)
						if err != nil {
							t.Fatal(err)
						}
						if control.Kind == protocolsession.PeerPathDemand {
							t.Fatalf("unexpected duplicate PeerPathDemand on recovery start: %+v", control)
						}
					}
				})
			})
		}
	})

	t.Run("network rotation hitting exhausted budget drops PeerPathDemand during waitForBudget", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			native := newTestNative(t, nativepeer.Config{
				Monitor:      networkstate.NewMonitor(fakeNetwork{}, time.Nanosecond),
				Now:          time.Now,
				Reachability: reachability.New(reachability.Config{Now: time.Now}),
			})
			defer native.Close(context.Background())

			controls := &fakePathControls{sent: make(chan []byte, 64)}
			owner, err := newTestPeerSet(t, Config{})
			if err != nil {
				t.Fatal(err)
			}
			attempts := make(chan *fakeAttempt, AttemptsPerWindow+2)
			path, err := owner.Open(t.Context(), PathConfig{
				SessionID:  protocolsession.ProtocolSessionID{43},
				PeerPathID: v2signal.PeerPathID{43},
				Demand:     ContentDemand,
				WavePolicy: WaveRetryContinuous,
				Native:     native,
				Controls:   controls,
				Content:    newTestLaneOwner(),
				Start: func(context.Context, v2signal.Binding) (Attempt, error) {
					a := newAttempt()
					attempts <- a
					return a, nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer path.Close()

			// Wait for Attempt 1 and startup PeerPathDemand(HoldFor>0).
			synctest.Wait()
			_ = receive(t, attempts)
			for {
				control, err := protocolsession.DecodePeerPathControl(receive(t, controls.sent))
				if err != nil {
					t.Fatal(err)
				}
				if control.Kind == protocolsession.PeerPathDemand && control.HoldFor > 0 {
					break
				}
			}
			drainPeerPathDemands(t, controls.sent)

			// Spend the remaining shared budget via immediate local network switches;
			// while budget remains, rotations must not emit zero-hold flicker.
			for i := 1; i < AttemptsPerWindow; i++ {
				path.handleNativeChange(t.Context(), nativepeer.Change{
					LocalNetworkChanged: true,
					NetworkGenerationID: uint64(i + 1),
				})
				synctest.Wait()
				_ = receive(t, attempts)
			}
			assertNoZeroHoldDemand(t, controls.sent)

			// One more local switch rotates into a fresh wave with an exhausted budget,
			// which must withdraw mapping demand before sleeping in waitForBudget.
			path.handleNativeChange(t.Context(), nativepeer.Change{
				LocalNetworkChanged: true,
				NetworkGenerationID: uint64(AttemptsPerWindow + 1),
			})
			synctest.Wait()
			if path.mappingDemand() {
				t.Fatal("mappingDemand() = true during waitForBudget after network rotation")
			}
			entryDemands := drainPeerPathDemands(t, controls.sent)
			if len(entryDemands) == 0 {
				t.Fatal("expected zero-hold PeerPathDemand before waitForBudget sleep")
			}
			for _, control := range entryDemands {
				if control.HoldFor != 0 {
					t.Fatalf("unexpected active PeerPathDemand entering waitForBudget: %+v", control)
				}
			}

			// Across the full ~75s refill wait (spanning two 30s ControlRefresh ticks),
			// no attempt starts and no active PeerPathDemand renewal is sent.
			time.Sleep(RefillWindow/AttemptsPerWindow - time.Nanosecond)
			synctest.Wait()
			if len(attempts) != 0 {
				t.Fatalf("unexpected attempt started before budget refill: %d", len(attempts))
			}
			if path.mappingDemand() {
				t.Fatal("mappingDemand() became true before waitForBudget completed")
			}
			refreshDemands := drainPeerPathDemands(t, controls.sent)
			if len(refreshDemands) == 0 {
				t.Fatal("expected ControlRefresh zero-hold PeerPathDemand frames during waitForBudget")
			}
			for _, control := range refreshDemands {
				if control.HoldFor != 0 {
					t.Fatalf("unexpected active PeerPathDemand during waitForBudget: %+v", control)
				}
			}

			// Once one attempt refills, recovery resumes and restores HoldFor=ControlLifetime.
			time.Sleep(time.Nanosecond)
			synctest.Wait()
			_ = receive(t, attempts)
			if !path.mappingDemand() {
				t.Fatal("mappingDemand() = false after waitForBudget resumed attempt")
			}
			sawActive := false
			for _, control := range drainPeerPathDemands(t, controls.sent) {
				if control.HoldFor == nativepeer.ControlLifetime {
					sawActive = true
				}
			}
			if !sawActive {
				t.Fatal("expected active PeerPathDemand after waitForBudget resumed attempt")
			}
		})
	})

	t.Run("content-to-browse downgrade clears resourceActive before waveBrowseDormant", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			native := newTestNative(t, nativepeer.Config{
				Monitor:      networkstate.NewMonitor(fakeNetwork{}, time.Nanosecond),
				Now:          time.Now,
				Reachability: reachability.New(reachability.Config{Now: time.Now}),
			})
			defer native.Close(context.Background())

			controls := &fakePathControls{sent: make(chan []byte, 64)}
			owner, err := newTestPeerSet(t, Config{})
			if err != nil {
				t.Fatal(err)
			}
			attempts := make(chan *fakeAttempt, 4)
			path, err := owner.Open(t.Context(), PathConfig{
				SessionID:  protocolsession.ProtocolSessionID{44},
				PeerPathID: v2signal.PeerPathID{44},
				Demand:     ContentDemand,
				WavePolicy: WaveRetryContinuous,
				Native:     native,
				Controls:   controls,
				Content:    newTestLaneOwner(),
				Start: func(context.Context, v2signal.Binding) (Attempt, error) {
					a := newAttempt()
					attempts <- a
					return a, nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer path.Close()

			// Attempt 1 runs under ContentDemand while the wave holds w.deferred != nil.
			synctest.Wait()
			first := receive(t, attempts)
			for {
				control, err := protocolsession.DecodePeerPathControl(receive(t, controls.sent))
				if err != nil {
					t.Fatal(err)
				}
				if control.Kind == protocolsession.PeerPathDemand && control.HoldFor > 0 {
					break
				}
			}
			drainPeerPathDemands(t, controls.sent)

			// Downgrade to BrowseDemand mid-attempt, then let the attempt end so the wave
			// releases w.deferred and parks in awaitContentDemand().
			if err := path.SetDemand(BrowseDemand); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			_ = first.Close()
			synctest.Wait()

			path.mu.Lock()
			activeWhileDormant := path.resourceActive
			path.mu.Unlock()
			if activeWhileDormant {
				t.Fatal("path.resourceActive = true while dormant in waveBrowseDormant")
			}

			// Exhaust the remaining shared attempt budget while dormant (confirming
			// defer w.releaseDeferred() refunded the wave's deferred reservation),
			// then wake with ContentDemand: no premature active PeerPathDemand
			// should flicker before budget refills.
			drained := 0
			for {
				refund, _ := owner.config.Budget.reserve(time.Now(), DefaultAttemptBudget)
				if refund == nil {
					break
				}
				refund(0)
				drained++
			}
			if drained != AttemptsPerWindow-1 {
				t.Fatalf("remaining attempt budget after browse dormancy = %d, want %d", drained, AttemptsPerWindow-1)
			}
			drainPeerPathDemands(t, controls.sent)

			if err := path.SetDemand(ContentDemand); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			if len(attempts) != 0 {
				t.Fatalf("unexpected attempt started while budget exhausted: %d", len(attempts))
			}
			if path.mappingDemand() {
				t.Fatal("mappingDemand() = true while waking into exhausted budget")
			}
			for _, control := range drainPeerPathDemands(t, controls.sent) {
				if control.HoldFor != 0 {
					t.Fatalf("unexpected active PeerPathDemand while waking into exhausted budget: %+v", control)
				}
			}

			// Once one attempt refills, the fresh wave starts and restores HoldFor=ControlLifetime.
			time.Sleep(RefillWindow / AttemptsPerWindow)
			synctest.Wait()
			_ = receive(t, attempts)
			if !path.mappingDemand() {
				t.Fatal("mappingDemand() = false after budget refilled and wave resumed")
			}
			sawActive := false
			for _, control := range drainPeerPathDemands(t, controls.sent) {
				if control.HoldFor == nativepeer.ControlLifetime {
					sawActive = true
				}
			}
			if !sawActive {
				t.Fatal("expected active PeerPathDemand after wave resumed")
			}
		})
	})
}
