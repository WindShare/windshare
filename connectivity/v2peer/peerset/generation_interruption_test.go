package peerset

import (
	"context"
	"errors"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	pion "github.com/pion/webrtc/v4"
	"github.com/windshare/windshare/connectivity/nativepeer"
	"github.com/windshare/windshare/connectivity/networkstate"
	"github.com/windshare/windshare/connectivity/pionpeer"
	"github.com/windshare/windshare/connectivity/reachability"
	"github.com/windshare/windshare/connectivity/v2signal"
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

	t.Run("replacement lease before notification counts as the first attempt on the new network", func(t *testing.T) {
		clock := newClock()
		sessionID := protocolsession.ProtocolSessionID{93}
		pathID := v2signal.PeerPathID{93}
		native := setupGenTwoNative(t, clock, sessionID, pathID)
		owner, err := newTestPeerSet(t, Config{Clock: clock})
		if err != nil {
			t.Fatal(err)
		}
		attempts := make(chan *fakeAttempt, AttemptsPerWave)
		path, err := owner.Open(t.Context(), PathConfig{
			SessionID: sessionID, PeerPathID: pathID,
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
		defer path.Close()

		_ = receive(t, attempts).Close()
		nextPathTimer(t, clock, DefaultAttemptBudget)
		backoff := nextPathTimer(t, clock, time.Second)
		clock.advance(time.Second)
		backoff.fire(clock.Now())
		_ = receive(t, attempts).Close()
		nextPathTimer(t, clock, DefaultAttemptBudget, nativepeer.ControlRefresh-time.Second)
		// A 2s wait would charge the first network's failure to the second.
		nextPathTimer(t, clock, time.Second, nativepeer.ControlRefresh-time.Second)
		path.handleNativeChange(t.Context(), nativepeer.Change{LocalNetworkChanged: true, NetworkGenerationID: 2})
		if path.hasConnectivityHint() {
			t.Fatal("delayed notification rearmed the same lease twice")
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
		result, progress := path.executeStart(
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
		if progress != attemptStarted || !errors.Is(result.Cause, errNetworkGenerationReplaced) {
			t.Fatalf("executeStart = (%+v, %v), want (errNetworkGenerationReplaced, attemptStarted)", result, progress)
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
	result, reason, _, interrupted = retiredPath.activeInterruption()
	if !interrupted || result.Scope != protocolsession.PeerFailurePathTerminal || !errors.Is(result.Cause, ErrPathTerminal) || reason != directReasonPathRetired {
		t.Fatalf("activeInterruption = (%+v, %q, %v), want PathTerminal/ErrPathTerminal/%q",
			result, reason, interrupted, directReasonPathRetired)
	}
}
