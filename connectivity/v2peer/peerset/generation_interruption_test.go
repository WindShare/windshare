package peerset

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	pion "github.com/pion/webrtc/v4"
	"github.com/windshare/windshare/connectivity/iceconfig"
	"github.com/windshare/windshare/connectivity/icepolicy"
	"github.com/windshare/windshare/connectivity/nativepeer"
	"github.com/windshare/windshare/connectivity/networkstate"
	"github.com/windshare/windshare/connectivity/pionpeer"
	"github.com/windshare/windshare/connectivity/reachability"
	"github.com/windshare/windshare/connectivity/v2signal"
	diag "github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/session"
	"github.com/windshare/windshare/core/session/protocolsession"
	transferlanes "github.com/windshare/windshare/core/transfer/lanes"
)

func TestStartWindowLocalNetworkChange(t *testing.T) {
	admittedOutcome := runStubReceiverAttemptOutcome(t, false)

	setupGenTwoNative := func(t *testing.T, clock *testClock, sessionID protocolsession.ProtocolSessionID, pathID v2signal.PeerPathID) *nativepeer.NativePeerConnectivity {
		t.Helper()
		source := &mutableNetworkSource{
			state: networkstate.State{
				Addresses: []networkstate.Address{{IP: netip.MustParseAddr("192.0.2.1"), InterfaceIndex: 1}},
			},
		}
		native := newTestNative(t, nativepeer.Config{
			Monitor:      networkstate.NewMonitor(source, time.Nanosecond),
			Now:          clock.Now,
			Reachability: reachability.New(reachability.Config{Now: clock.Now}),
			Connect: func(pion.Configuration, pionpeer.AttemptConfig) (*pionpeer.Connection, error) {
				return nil, errors.New("capture")
			},
		})
		t.Cleanup(func() { _ = native.Close(context.Background()) })
		changes, err := native.SetDemand([16]byte(sessionID), pathID, true, false)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = native.NewPeerConnection(t.Context(), nativepeer.AttemptRequest{
			ProtocolSessionID: [16]byte(sessionID),
			Binding:           v2signal.Binding{PeerPathID: pathID, AttemptID: v2signal.AttemptID{1}, AttemptSequence: 1},
		})
		if got := native.Generation([16]byte(sessionID), pathID); got != 1 {
			t.Fatalf("initial native.Generation = %d, want 1", got)
		}
		source.mu.Lock()
		source.state.ResumeSequence++
		source.mu.Unlock()
		native.Maintain(t.Context())
		clock.advance(time.Millisecond)
		native.Maintain(t.Context())
		if got := native.NetworkGeneration(); got != 2 {
			t.Fatalf("native.NetworkGeneration = %d, want 2", got)
		}
		// Drain the buffered gen-2 notification so the test controls the exact
		// moment handleNativeChange delivers it during start().
		select {
		case <-changes:
		default:
		}
		return native
	}

	t.Run("replacement lease before notification rotates to a fresh wave, emits restart once, and ignores delayed notice", func(t *testing.T) {
		clock := newClock()
		sessionID := protocolsession.ProtocolSessionID{93}
		pathID := v2signal.PeerPathID{93}
		stream, err := diag.NewStream(8, nil)
		if err != nil {
			t.Fatal(err)
		}
		native := setupGenTwoNative(t, clock, sessionID, pathID)
		owner, err := newTestPeerSet(t, Config{Clock: clock})
		if err != nil {
			t.Fatal(err)
		}
		attempts := make(chan *fakeAttempt, AttemptsPerWave+1)
		path, err := owner.Open(t.Context(), PathConfig{
			Trace: stream.Sink(), SessionID: sessionID, PeerPathID: pathID,
			Native: native, Demand: ContentDemand, Content: newTestLaneOwner(),
			Start: func(ctx context.Context, binding v2signal.Binding) (Attempt, error) {
				if binding.AttemptSequence == 2 {
					_, _ = native.NewPeerConnection(ctx, nativepeer.AttemptRequest{
						ProtocolSessionID: [16]byte(sessionID), Binding: binding,
					})
				}
				a := newAttempt()
				attempts <- a
				return a, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		_ = receive(t, attempts).Close()
		nextPathTimer(t, clock, DefaultAttemptBudget)
		backoff := nextPathTimer(t, clock, time.Second)
		clock.advance(time.Second)
		backoff.fire(clock.Now())

		// Sequence 2 installs gen-2 lease and fails; Wave 1 rotates cleanly to Wave 2
		// on gen 2, launching Wave 2 Attempt 1 immediately with a fresh 1s backoff.
		_ = receive(t, attempts).Close()
		nextPathTimer(t, clock, DefaultAttemptBudget, nativepeer.ControlRefresh-time.Second)
		_ = receive(t, attempts).Close()
		nextPathTimer(t, clock, DefaultAttemptBudget, nativepeer.ControlRefresh-time.Second)
		nextPathTimer(t, clock, time.Second, nativepeer.ControlRefresh-time.Second)
		path.handleNativeChange(t.Context(), nativepeer.Change{LocalNetworkChanged: true, NetworkGenerationID: 2})
		if path.hasConnectivityHint() {
			t.Fatal("delayed notification rearmed the same lease twice")
		}
		_ = path.Close()

		records := collectWaveRestartRecords(stream)
		if len(records) != 1 ||
			records[0].Payload().Get("reason").Text() != directReasonNetworkChanged ||
			records[0].Payload().Get("network_generation_id").Uint() != 2 ||
			records[0].Payload().Get("attempts").Present() {
			t.Fatalf("replacement wave restart records = %+v, want single gen-2 restart without attempts", records)
		}
	})

	t.Run("same-generation notice during start does not abort fresh attempt", func(t *testing.T) {
		clock := newClock()
		sessionID := protocolsession.ProtocolSessionID{91}
		pathID := v2signal.PeerPathID{91}
		native := setupGenTwoNative(t, clock, sessionID, pathID)
		lanes := newSupervisionLaneOwner(t, sessionID)
		owner, err := newTestPeerSet(t, Config{Clock: clock})
		if err != nil {
			t.Fatal(err)
		}
		lane := session.LaneIdentity{ID: 61, Epoch: 1}
		var starts atomic.Int32
		var pathRef atomic.Pointer[Path]
		readyToStart := make(chan struct{})
		path, err := owner.Open(t.Context(), PathConfig{
			SessionID:  sessionID,
			PeerPathID: pathID,
			Demand:     ContentDemand,
			Native:     native,
			Content:    lanes,
			Start: func(ctx context.Context, binding v2signal.Binding) (Attempt, error) {
				<-readyToStart
				starts.Add(1)
				// Install the gen-2 lease, then deliver the delayed gen-2
				// LocalNetworkChanged while start() is still executing.
				_, _ = native.NewPeerConnection(ctx, nativepeer.AttemptRequest{
					ProtocolSessionID: [16]byte(sessionID),
					Binding:           binding,
				})
				p := pathRef.Load()
				p.handleNativeChange(ctx, nativepeer.Change{
					LocalNetworkChanged: true,
					NetworkGenerationID: 2,
				})
				lanes.attach(lane)
				a := newSelfExitingAttempt(lane, admittedOutcome)
				_ = a.Close()
				return a, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer path.Close()
		path.mu.Lock()
		path.networkGeneration = 1
		path.mu.Unlock()
		pathRef.Store(path)
		close(readyToStart)

		receive(t, path.Ready())

		if got := starts.Load(); got != 1 {
			t.Fatalf("start count = %d, want 1 (delayed same-generation change aborted fresh attempt)", got)
		}
		active, ok := path.Lane()
		if !ok || active != lane {
			t.Fatalf("active lane = (%+v, %v), want (%+v, true)", active, ok, lane)
		}
		if hints := pendingHints(path); hints.localNetwork {
			t.Fatalf("same-generation start retained localNetwork hint: %+v", hints)
		}
		if result, _, _, interrupted := path.activeInterruption(); interrupted {
			t.Fatalf("healthy gen-2 lane remained interrupted: %+v", result)
		}
	})

	t.Run("next-generation notice during start interrupts immediately and keeps localNetwork hint", func(t *testing.T) {
		clock := newClock()
		sessionID := protocolsession.ProtocolSessionID{92}
		pathID := v2signal.PeerPathID{92}
		native := setupGenTwoNative(t, clock, sessionID, pathID)
		lanes := newSupervisionLaneOwner(t, sessionID)
		owner, err := newTestPeerSet(t, Config{Clock: clock})
		if err != nil {
			t.Fatal(err)
		}
		path := &Path{
			owner:             owner,
			key:               pathKey{session: sessionID, path: pathID},
			ctx:               t.Context(),
			demand:            ContentDemand,
			resourceActive:    true,
			networkGeneration: 1,
			config:            PathConfig{Demand: ContentDemand, Native: native, Content: lanes},
			wake:              make(chan struct{}, 1),
			resourceChanges:   make(chan struct{}, 1),
			done:              make(chan struct{}),
			ready:             make(chan struct{}),
		}
		lane := session.LaneIdentity{ID: 62, Epoch: 1}
		exec := path.executeStart(
			func(ctx context.Context, binding v2signal.Binding) (Attempt, error) {
				_, _ = native.NewPeerConnection(ctx, nativepeer.AttemptRequest{
					ProtocolSessionID: [16]byte(sessionID),
					Binding:           binding,
				})
				// A newer generation (gen 3) supersedes this gen-2 attempt while start()
				// is running; drain p.wake to verify awaitAttemptAdmission checks on entry.
				path.handleNativeChange(ctx, nativepeer.Change{
					LocalNetworkChanged: true,
					NetworkGenerationID: 3,
				})
				select {
				case <-path.wake:
				default:
				}
				lanes.attach(lane)
				a := newSelfExitingAttempt(lane, admittedOutcome)
				_ = a.Close()
				return a, nil
			},
			v2signal.Binding{PeerPathID: pathID, AttemptID: v2signal.AttemptID{2}, AttemptSequence: 2},
			DefaultAttemptBudget,
			func(time.Duration) {},
		)
		if exec.progress != attemptStarted || !errors.Is(exec.result.Cause, errNetworkGenerationReplaced) {
			t.Fatalf("executeStart = (%+v, %v), want (errNetworkGenerationReplaced, attemptStarted)", exec.result, exec.progress)
		}
		if signalled(path.Ready()) {
			t.Fatal("superseded gen-2 attempt published Ready")
		}
		if _, usable := lanes.UsableLaneDone(lane); usable {
			t.Fatal("superseded gen-2 attempt left lane attached")
		}
		if hints := pendingHints(path); !hints.localNetwork {
			t.Fatalf("gen-3 supersession cleared localNetwork hint: %+v", hints)
		}
	})

	t.Run("unversioned local network change is ignored", func(t *testing.T) {
		path := &Path{
			ctx:               t.Context(),
			demand:            ContentDemand,
			networkGeneration: 1,
			activeGeneration:  1,
			wake:              make(chan struct{}, 1),
		}
		path.handleNativeChange(t.Context(), nativepeer.Change{
			LocalNetworkChanged: true,
			NetworkGenerationID: 0,
		})
		if hints := pendingHints(path); hints.localNetwork {
			t.Fatalf("unversioned LocalNetworkChanged mutated hints: %+v", hints)
		}
		if result, _, _, interrupted := path.activeInterruption(); interrupted {
			t.Fatalf("unversioned LocalNetworkChanged interrupted active attempt: %+v", result)
		}
	})

	t.Run("replacement wave resets native ICE profile selection via BeginWave", func(t *testing.T) {
		clock := newClock()
		sessionID := protocolsession.ProtocolSessionID{94}
		pathID := v2signal.PeerPathID{94}
		var endpoints []icepolicy.Endpoint
		for i := range 4 {
			id := fmt.Sprint(i)
			endpoints = append(endpoints, icepolicy.Endpoint{
				ID: id, URL: "stun:stun" + id + ".example:3478",
				Family: "any", Trust: "local", Enabled: true, FailureDomain: id,
			})
		}
		pool, err := icepolicy.NewICEEndpointPool(endpoints)
		if err != nil {
			t.Fatal(err)
		}
		source := &mutableNetworkSource{
			state: networkstate.State{
				Addresses: []networkstate.Address{{IP: netip.MustParseAddr("192.0.2.1"), InterfaceIndex: 1}},
			},
		}
		var capturedMu sync.Mutex
		var captured [][]iceconfig.STUNServer
		native := newTestNative(t, nativepeer.Config{
			Monitor:      networkstate.NewMonitor(source, time.Nanosecond),
			Now:          clock.Now,
			Pool:         func() icepolicy.ICEEndpointPool { return pool },
			Reachability: reachability.New(reachability.Config{Now: clock.Now}),
			Connect: func(_ pion.Configuration, cfg pionpeer.AttemptConfig) (*pionpeer.Connection, error) {
				capturedMu.Lock()
				captured = append(captured, cfg.ICE.DiscoveryServers())
				capturedMu.Unlock()
				return nil, errors.New("capture")
			},
		})
		defer native.Close(context.Background())

		owner, err := newTestPeerSet(t, Config{Clock: clock})
		if err != nil {
			t.Fatal(err)
		}
		attempts := make(chan *fakeAttempt, 6)
		path, err := owner.Open(t.Context(), PathConfig{
			SessionID: sessionID, PeerPathID: pathID,
			Native: native, Demand: ContentDemand, Content: newTestLaneOwner(),
			Start: func(ctx context.Context, binding v2signal.Binding) (Attempt, error) {
				if binding.AttemptSequence == 3 {
					// Advance the local network generation inside Start so Attempt 3
					// installs the gen-2 lease directly and triggers a clean gen-2 wave.
					source.mu.Lock()
					source.state.ResumeSequence++
					source.mu.Unlock()
					native.Maintain(ctx)
					clock.advance(time.Millisecond)
				}
				_, _ = native.NewPeerConnection(ctx, nativepeer.AttemptRequest{
					ProtocolSessionID: [16]byte(sessionID), Binding: binding,
				})
				if binding.AttemptSequence == 3 && native.Generation([16]byte(sessionID), pathID) != 2 {
					t.Errorf("attempt 3 generation = %d, want 2", native.Generation([16]byte(sessionID), pathID))
				}
				a := newAttempt()
				attempts <- a
				return a, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer path.Close()

		wantTimer := func(want time.Duration) *testTimer {
			t.Helper()
			for {
				timer := receive(t, clock.timers)
				if timer.duration == want {
					return timer
				}
				// Drain unrelated background nativepeer.ControlRefresh timers (10s < d <= 30s).
				if timer.duration > MappingOpportunityDelay && timer.duration <= nativepeer.ControlRefresh {
					continue
				}
				t.Fatalf("timer %s, want %s", timer.duration, want)
			}
		}

		// Wave 1 Attempt 1 (primary) and Attempt 2 (backup, profileStage == 2).
		first := receive(t, attempts)
		wantTimer(DefaultAttemptBudget)
		_ = first.Close()
		b1 := wantTimer(time.Second)
		clock.advance(time.Second)
		b1.fire(clock.Now())

		second := receive(t, attempts)
		wantTimer(DefaultAttemptBudget)
		_ = second.Close()
		b2 := wantTimer(2 * time.Second)
		clock.advance(2 * time.Second)
		b2.fire(clock.Now())

		mappingWait := wantTimer(MappingOpportunityDelay - 3*time.Second)
		clock.advance(MappingOpportunityDelay - 3*time.Second)
		mappingWait.fire(clock.Now())

		// Attempt 3 installs gen-2 lease and fails; Wave 2 starts cleanly at 0ms
		// and calls BeginWave so its Attempt 1 and Attempt 2 rotate Primary -> Backup STUN.
		third := receive(t, attempts)
		wantTimer(DefaultAttemptBudget)
		_ = third.Close()

		gen2First := receive(t, attempts)
		wantTimer(DefaultAttemptBudget)
		_ = gen2First.Close()

		bNew1 := wantTimer(time.Second)
		clock.advance(time.Second)
		bNew1.fire(clock.Now())
		gen2Second := receive(t, attempts)
		wantTimer(DefaultAttemptBudget)
		_ = gen2Second.Close()

		capturedMu.Lock()
		got := slices.Clone(captured)
		capturedMu.Unlock()
		if len(got) < 5 {
			t.Fatalf("captured %d profiles, want at least 5", len(got))
		}
		// Without Native.BeginWave at Wave 2 start, gen 2 attempts 4 and 5
		// stay pinned to Wave 1's backup profile (profileStage == 2).
		if slices.Equal(got[3], got[4]) {
			t.Fatalf("replacement wave did not reset profile rotation: attempt4=%v attempt5=%v", got[3], got[4])
		}
	})

	t.Run("synchronous Start failure after installing replacement lease does not swallow LocalNetworkChanged", func(t *testing.T) {
		clock := newClock()
		sessionID := protocolsession.ProtocolSessionID{95}
		pathID := v2signal.PeerPathID{95}
		native := setupGenTwoNative(t, clock, sessionID, pathID)
		owner, err := newTestPeerSet(t, Config{Clock: clock})
		if err != nil {
			t.Fatal(err)
		}
		attempts := make(chan *fakeAttempt, AttemptsPerWave+1)
		path, err := owner.Open(t.Context(), PathConfig{
			SessionID: sessionID, PeerPathID: pathID,
			Native: native, Demand: ContentDemand, Content: newTestLaneOwner(),
			Start: func(ctx context.Context, binding v2signal.Binding) (Attempt, error) {
				if binding.AttemptSequence == 2 {
					_, _ = native.NewPeerConnection(ctx, nativepeer.AttemptRequest{
						ProtocolSessionID: [16]byte(sessionID), Binding: binding,
					})
					return nil, errors.New("connect failed")
				}
				a := newAttempt()
				attempts <- a
				return a, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer path.Close()

		_ = receive(t, attempts).Close()
		nextPathTimer(t, clock, DefaultAttemptBudget)
		backoff := nextPathTimer(t, clock, time.Second)
		clock.advance(time.Second)
		backoff.fire(clock.Now())

		// Sequence 2 installed the gen-2 lease and failed synchronously before
		// LocalNetworkChanged arrived; resourceDemand must NOT have advanced
		// networkGeneration and swallowed the subsequent LocalNetworkChanged(gen=2).
		nextPathTimer(t, clock, DefaultAttemptBudget, nativepeer.ControlRefresh-time.Second)
		nextPathTimer(t, clock, 2*time.Second, nativepeer.ControlRefresh-time.Second)
		path.resourceDemand(false)
		path.handleNativeChange(t.Context(), nativepeer.Change{LocalNetworkChanged: true, NetworkGenerationID: 2})

		third := receive(t, attempts)
		nextPathTimer(t, clock, DefaultAttemptBudget, nativepeer.ControlRefresh-time.Second)
		_ = third.Close()
		// Closing sequence 3 proves Wave 2 started fresh on gen 2 (1s backoff, not 3s).
		nextPathTimer(t, clock, time.Second, nativepeer.ControlRefresh-time.Second)
		if path.hasConnectivityHint() {
			t.Fatalf("gen-2 launch retained stale hints: %+v", pendingHints(path))
		}
		path.handleNativeChange(t.Context(), nativepeer.Change{LocalNetworkChanged: true, NetworkGenerationID: 2})
		if path.hasConnectivityHint() {
			t.Fatalf("duplicate gen-2 notice rearmed the same lease twice: %+v", pendingHints(path))
		}
	})

	t.Run("resourceDemand leaves generation and replacement state untouched while observeLeaseGeneration stays read-only", func(t *testing.T) {
		clock := newClock()
		sessionID := protocolsession.ProtocolSessionID{96}
		pathID := v2signal.PeerPathID{96}
		native := setupGenTwoNative(t, clock, sessionID, pathID)
		_, _ = native.NewPeerConnection(t.Context(), nativepeer.AttemptRequest{
			ProtocolSessionID: [16]byte(sessionID),
			Binding:           v2signal.Binding{PeerPathID: pathID, AttemptID: v2signal.AttemptID{2}, AttemptSequence: 2},
		})
		path := &Path{
			key:               pathKey{session: sessionID, path: pathID},
			demand:            ContentDemand,
			resourceActive:    true,
			networkGeneration: 1,
			config:            PathConfig{Demand: ContentDemand, Native: native},
		}
		path.resourceDemand(false)
		path.mu.Lock()
		gotNetGen := path.networkGeneration
		gotReplacedGen := path.replacedGeneration
		gotHints := hintFlagsOf(path.hints)
		path.mu.Unlock()
		if gotNetGen != 1 || gotReplacedGen != 0 || gotHints.any() {
			t.Fatalf("resourceDemand mutated generation/replacement state: netGen=%d replacedGen=%d hints=%+v",
				gotNetGen, gotReplacedGen, gotHints)
		}
		if got := path.observeLeaseGeneration(); got != 2 {
			t.Fatalf("observeLeaseGeneration = %d, want 2", got)
		}
		path.mu.Lock()
		gotNetGen = path.networkGeneration
		gotReplacedGen = path.replacedGeneration
		gotHints = hintFlagsOf(path.hints)
		path.mu.Unlock()
		if gotNetGen != 2 || gotReplacedGen != 0 || gotHints.any() {
			t.Fatalf("observeLeaseGeneration mutated replacement state: netGen=%d replacedGen=%d hints=%+v",
				gotNetGen, gotReplacedGen, gotHints)
		}
	})
}

func TestRecoverContentGenerationGuards(t *testing.T) {
	lane := session.LaneIdentity{ID: 71, Epoch: 1}
	laneDone := make(chan struct{})
	native := newTestNative(t, nativepeer.Config{ObservationCapacity: 8})
	path := &Path{
		ctx:               t.Context(),
		demand:            ContentDemand,
		networkGeneration: 1,
		activeGeneration:  1,
		lane:              lane,
		laneDone:          laneDone,
		config:            PathConfig{Native: native},
		wake:              make(chan struct{}, 1),
	}
	if !path.recoverContentGeneration(transferlanes.Identity(lane)) {
		t.Fatal("first recoverContentGeneration did not trigger recovery")
	}
	event := receive(t, native.Observations())
	if event.Lifecycle == nil || event.Lifecycle.Kind != nativepeer.ContentRecoveryRequested {
		t.Fatalf("first recoverContentGeneration observation = %+v, want %q", event.Lifecycle, nativepeer.ContentRecoveryRequested)
	}
	if path.recoverContentGeneration(transferlanes.Identity(lane)) {
		t.Fatal("duplicate recoverContentGeneration triggered twice for the same lane")
	}
	result, reason, _, interrupted := path.activeInterruption()
	if !interrupted || !errors.Is(result.Cause, errContentRouteExhausted) || reason != directReasonContentStalled {
		t.Fatalf("activeInterruption = (%+v, %q, %v), want errContentRouteExhausted/%q",
			result, reason, interrupted, directReasonContentStalled)
	}

	// A pending local network replacement takes precedence and suppresses
	// redundant content-stall recovery on the superseded lane.
	path.contentRestartLane = session.LaneIdentity{}
	path.handleNativeChange(t.Context(), nativepeer.Change{
		LocalNetworkChanged: true,
		NetworkGenerationID: 2,
	})
	if path.recoverContentGeneration(transferlanes.Identity(lane)) {
		t.Fatal("recoverContentGeneration accepted lane already superseded by local network change")
	}
	result, reason, _, interrupted = path.activeInterruption()
	if !interrupted || !errors.Is(result.Cause, errNetworkGenerationReplaced) || reason != directReasonNetworkChanged {
		t.Fatalf("activeInterruption = (%+v, %q, %v), want errNetworkGenerationReplaced/%q",
			result, reason, interrupted, directReasonNetworkChanged)
	}

	// Path retirement is absorbing and must suppress content-stall recovery and
	// its observation even before supervision clears laneDone.
	retiredPath := &Path{
		ctx:               t.Context(),
		demand:            ContentDemand,
		networkGeneration: 1,
		activeGeneration:  1,
		lane:              lane,
		laneDone:          laneDone,
		config:            PathConfig{Native: native},
		wake:              make(chan struct{}, 1),
	}
	retiredPath.handleNativeChange(t.Context(), nativepeer.Change{Retired: true})
	if retiredPath.recoverContentGeneration(transferlanes.Identity(lane)) {
		t.Fatal("recoverContentGeneration accepted retired path")
	}
	if retiredPath.contentRestartLane != (session.LaneIdentity{}) {
		t.Fatalf("retired path recorded contentRestartLane = %+v, want zero", retiredPath.contentRestartLane)
	}
	select {
	case unexpected := <-native.Observations():
		t.Fatalf("suppressed recoverContentGeneration emitted observation: %+v", unexpected)
	default:
	}
	retiredPath.advanceNetworkGeneration(2)
	if retiredPath.networkGeneration != 1 {
		t.Fatalf("retired path advanced networkGeneration to %d, want 1", retiredPath.networkGeneration)
	}
	result, reason, _, interrupted = retiredPath.activeInterruption()
	if !interrupted || result.Scope != protocolsession.PeerFailurePathTerminal || !errors.Is(result.Cause, ErrPathTerminal) || reason != directReasonPathRetired {
		t.Fatalf("activeInterruption = (%+v, %q, %v), want PathTerminal/ErrPathTerminal/%q",
			result, reason, interrupted, directReasonPathRetired)
	}
}

func TestSyncStartFailureGenerationAlignment(t *testing.T) {
	openPrepared := func(t *testing.T, genFor func(call int) uint64, failCall int) (*Path, *diag.Stream, <-chan *fakeAttempt) {
		t.Helper()
		stream, err := diag.NewStream(8, nil)
		if err != nil {
			t.Fatal(err)
		}
		owner, err := newTestPeerSet(t, Config{})
		if err != nil {
			t.Fatal(err)
		}
		attempts := make(chan *fakeAttempt, 4)
		prepareCalls := 0
		path, err := owner.Open(t.Context(), PathConfig{
			Trace:   stream.Sink(),
			Demand:  ContentDemand,
			Content: newTestLaneOwner(),
			Prepare: func(context.Context, v2signal.Binding, time.Duration) (PreparedStarter, error) {
				prepareCalls++
				call := prepareCalls
				return PreparedStarter{
					Close:               func() {},
					NetworkGenerationID: genFor(call),
					Start: func(context.Context, v2signal.Binding) (Attempt, error) {
						if call == failCall {
							return nil, errors.New("transient bind failed")
						}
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
		return path, stream, attempts
	}

	t.Run("brand-new wave Attempt 1 sync Start failure aligns networkGeneration and preserves 1s backoff", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			path, stream, attempts := openPrepared(t, func(int) uint64 { return 2 }, 1)

			// Attempt 1 binds the brand-new wave and Path to gen 2 and enters 1s backoff.
			synctest.Wait()
			if len(attempts) != 0 {
				t.Fatalf("unexpected start before 1s backoff elapsed: %d", len(attempts))
			}

			// Delayed same-generation LocalNetworkChanged must neither record an
			// unsettled localNetwork hint nor bypass Attempt 1's 1s backoff.
			path.handleNativeChange(t.Context(), nativepeer.Change{
				LocalNetworkChanged: true,
				NetworkGenerationID: 2,
			})
			synctest.Wait()
			if hints := pendingHints(path); hints.any() {
				t.Fatalf("delayed same-gen notice recorded pending hints: %+v", hints)
			}
			time.Sleep(time.Second - time.Nanosecond)
			synctest.Wait()
			if len(attempts) != 0 {
				t.Fatalf("delayed same-gen notice bypassed Attempt 1 1s backoff: starts=%d", len(attempts))
			}
			time.Sleep(time.Nanosecond)
			synctest.Wait()
			select {
			case a := <-attempts:
				_ = a.Close()
			default:
				t.Fatal("Attempt 2 did not launch after 1s backoff")
			}
			_ = path.Close()

			if records := collectWaveRestartRecords(stream); len(records) != 0 {
				t.Fatalf("Attempt 1 sync Start failure emitted bogus wave restart: %+v", records)
			}
		})
	})

	t.Run("cold-start Attempt 1 gen-1 sync Start failure lets Attempt 2 gen-2 replacement rotate cleanly", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			path, stream, attempts := openPrepared(t, func(call int) uint64 {
				if call == 1 {
					return 1
				}
				return 2
			}, 1)

			// Attempt 1 fails synchronously on gen 1 and aligns networkGeneration=1.
			synctest.Wait()
			time.Sleep(time.Second)
			synctest.Wait()

			// Attempt 2 runs on gen 2 before LocalNetworkChanged(gen=2) arrives;
			// failing Attempt 2 must rotate immediately to a fresh Wave 2 on gen 2.
			_ = receive(t, attempts).Close()
			synctest.Wait()

			var wave2First *fakeAttempt
			select {
			case wave2First = <-attempts:
			default:
				t.Fatal("Attempt 2 replacement gen-2 failure did not rotate immediately to Wave 2")
			}
			_ = wave2First.Close()
			synctest.Wait()

			// Delayed gen-2 notice must not bypass Wave 2's fresh 1s Attempt 1 backoff.
			path.handleNativeChange(t.Context(), nativepeer.Change{
				LocalNetworkChanged: true,
				NetworkGenerationID: 2,
			})
			synctest.Wait()
			if hints := pendingHints(path); hints.any() {
				t.Fatalf("delayed gen-2 notice left pending hints on Wave 2: %+v", hints)
			}
			time.Sleep(time.Second - time.Nanosecond)
			synctest.Wait()
			if len(attempts) != 0 {
				t.Fatal("Wave 2 Attempt 1 backoff was bypassed")
			}
			time.Sleep(time.Nanosecond)
			synctest.Wait()
			select {
			case a := <-attempts:
				_ = a.Close()
			default:
				t.Fatal("Wave 2 Attempt 2 did not launch after fresh 1s backoff")
			}
			_ = path.Close()

			records := collectWaveRestartRecords(stream)
			if len(records) != 1 || records[0].Payload().Get("network_generation_id").Uint() != 2 {
				t.Fatalf("wave restart records = %+v, want single gen-2 restart", records)
			}
		})
	})

	t.Run("mid-wave Attempt 2 sync Start failure on prepared gen 2 does not swallow delayed LocalNetworkChanged", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			path, stream, attempts := openPrepared(t, func(call int) uint64 {
				if call == 1 {
					return 1
				}
				return 2
			}, 2)

			// Attempt 1 runs on gen 1 and fails; Attempt 2 prepares gen 2 and fails synchronously.
			_ = receive(t, attempts).Close()
			synctest.Wait()
			time.Sleep(time.Second)
			synctest.Wait()
			if len(attempts) != 0 {
				t.Fatalf("unexpected start during Attempt 2 failure backoff: %d", len(attempts))
			}

			// Delayed LocalNetworkChanged(gen=2) must NOT be swallowed by Attempt 2's
			// failed Start and must immediately rotate to a fresh gen-2 wave.
			path.handleNativeChange(t.Context(), nativepeer.Change{
				LocalNetworkChanged: true,
				NetworkGenerationID: 2,
			})
			synctest.Wait()

			var wave2First *fakeAttempt
			select {
			case wave2First = <-attempts:
			default:
				t.Fatal("delayed LocalNetworkChanged(gen=2) was swallowed after mid-wave sync Start failure")
			}
			_ = wave2First.Close()
			synctest.Wait()
			time.Sleep(time.Second)
			synctest.Wait()
			select {
			case a := <-attempts:
				_ = a.Close()
			default:
				t.Fatal("Wave 2 Attempt 2 did not launch after fresh 1s backoff")
			}
			_ = path.Close()

			records := collectWaveRestartRecords(stream)
			if len(records) != 1 || records[0].Payload().Get("network_generation_id").Uint() != 2 {
				t.Fatalf("wave restart records = %+v, want single gen-2 restart", records)
			}
		})
	})
}
