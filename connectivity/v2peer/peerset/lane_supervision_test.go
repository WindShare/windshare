package peerset

import (
	"context"
	"errors"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"weak"

	pion "github.com/pion/webrtc/v4"
	"github.com/windshare/windshare/connectivity/nativepeer"
	"github.com/windshare/windshare/connectivity/networkstate"
	"github.com/windshare/windshare/connectivity/reachability"
	"github.com/windshare/windshare/connectivity/v2peer"
	"github.com/windshare/windshare/connectivity/v2signal"
	diag "github.com/windshare/windshare/core/diagnostics"
	framechannel "github.com/windshare/windshare/core/framechannel"
	"github.com/windshare/windshare/core/session"
	"github.com/windshare/windshare/core/session/peerslot"
	"github.com/windshare/windshare/core/session/protocolsession"
	receiversession "github.com/windshare/windshare/core/session/receiversession"
	transferlanes "github.com/windshare/windshare/core/transfer/lanes"
)

type selfExitingAttempt struct {
	done    chan struct{}
	once    sync.Once
	lane    session.LaneIdentity
	outcome v2peer.ReceiverAttemptOutcome
}

func newSelfExitingAttempt(lane session.LaneIdentity, outcome v2peer.ReceiverAttemptOutcome) *selfExitingAttempt {
	return &selfExitingAttempt{
		done:    make(chan struct{}),
		lane:    lane,
		outcome: outcome,
	}
}

func (a *selfExitingAttempt) Done() <-chan struct{} { return a.done }
func (a *selfExitingAttempt) Lane() (session.LaneIdentity, bool) {
	if !a.outcome.Admitted() {
		return session.LaneIdentity{}, false
	}
	return a.lane, a.lane.ID != 0
}
func (a *selfExitingAttempt) Outcome() v2peer.ReceiverAttemptOutcome { return a.outcome }
func (a *selfExitingAttempt) Err() error                             { return a.outcome.RetainedCause() }
func (a *selfExitingAttempt) Close() error {
	a.once.Do(func() { close(a.done) })
	return nil
}

type supervisionStubPeer struct {
	mu            sync.Mutex
	local         *pion.SessionDescription
	onCandidate   func(*pion.ICECandidate)
	onState       func(pion.PeerConnectionState)
	onDataChannel func(*pion.DataChannel)
}

func (p *supervisionStubPeer) OnICECandidate(fn func(*pion.ICECandidate)) {
	p.mu.Lock()
	p.onCandidate = fn
	p.mu.Unlock()
}
func (p *supervisionStubPeer) OnConnectionStateChange(fn func(pion.PeerConnectionState)) {
	p.mu.Lock()
	p.onState = fn
	p.mu.Unlock()
}
func (p *supervisionStubPeer) OnDataChannel(fn func(*pion.DataChannel)) {
	p.mu.Lock()
	p.onDataChannel = fn
	p.mu.Unlock()
}
func (*supervisionStubPeer) CreateDataChannel(string, *pion.DataChannelInit) (*pion.DataChannel, error) {
	return &pion.DataChannel{}, nil
}
func (*supervisionStubPeer) CreateOffer(*pion.OfferOptions) (pion.SessionDescription, error) {
	return pion.SessionDescription{Type: pion.SDPTypeOffer, SDP: "v=0\r\n"}, nil
}
func (p *supervisionStubPeer) SetLocalDescription(d pion.SessionDescription) error {
	p.local = &d
	return nil
}
func (p *supervisionStubPeer) LocalDescription() *pion.SessionDescription { return p.local }
func (*supervisionStubPeer) SetRemoteDescription(pion.SessionDescription) error {
	return nil
}
func (*supervisionStubPeer) AddICECandidate(pion.ICECandidateInit) error { return nil }
func (*supervisionStubPeer) Close() error                                { return nil }
func (*supervisionStubPeer) SelectedPeerRoute() (transferlanes.Route, bool) {
	return transferlanes.RouteDirect, true
}

type supervisionStubChannel struct {
	opened chan struct{}
	done   chan struct{}
	once   sync.Once
}

func newSupervisionStubChannel(openImmediately bool) *supervisionStubChannel {
	ch := &supervisionStubChannel{opened: make(chan struct{}), done: make(chan struct{})}
	if openImmediately {
		close(ch.opened)
	}
	return ch
}

func (*supervisionStubChannel) Send(context.Context, framechannel.Frame) error         { return nil }
func (*supervisionStubChannel) SendTerminal(context.Context, framechannel.Frame) error { return nil }
func (c *supervisionStubChannel) Recv() <-chan framechannel.Frame                      { return nil }
func (*supervisionStubChannel) State() framechannel.ChannelState                       { return framechannel.Open }
func (c *supervisionStubChannel) Opened() <-chan struct{}                              { return c.opened }
func (c *supervisionStubChannel) Done() <-chan struct{}                                { return c.done }
func (*supervisionStubChannel) Err() error                                             { return nil }
func (c *supervisionStubChannel) Fail(error)                                           { _ = c.Close() }
func (c *supervisionStubChannel) Close() error {
	c.once.Do(func() { close(c.done) })
	return nil
}

type supervisionStubControl struct {
	kind protocolsession.MessageKind
	body []byte
}

func (c supervisionStubControl) Kind() protocolsession.MessageKind { return c.kind }
func (c supervisionStubControl) Body() []byte                      { return c.body }

type supervisionStubOp struct {
	binding  v2peer.ReceiverSignalingOperationBinding
	controls chan v2peer.ReceiverControl
	done     chan struct{}
	once     sync.Once
	mu       sync.Mutex
	terminal v2peer.ReceiverSignalingTermination
}

func (*supervisionStubOp) OperationID() protocolsession.OperationID {
	return protocolsession.OperationID(7)
}
func (*supervisionStubOp) MaximumContinuations() (int, bool) {
	return v2peer.DefaultMaxCandidates, true
}
func (*supervisionStubOp) SendCandidate(context.Context, []byte) (protocolsession.OperationDisposition, error) {
	return protocolsession.OperationDeliver, nil
}
func (o *supervisionStubOp) Receive(ctx context.Context) v2peer.ReceiverSignalingReceiveResult {
	select {
	case <-ctx.Done():
		return v2peer.NewReceiverSignalingTerminationResult(v2peer.NewReceiverSignalingLocalTermination(o.binding, ctx.Err()))
	case <-o.done:
		o.mu.Lock()
		term := o.terminal
		o.mu.Unlock()
		return v2peer.NewReceiverSignalingTerminationResult(term)
	case control := <-o.controls:
		return v2peer.NewReceiverSignalingControlResult(control)
	}
}
func (o *supervisionStubOp) RetireAdmitted() v2peer.ReceiverSignalingTermination {
	o.once.Do(func() {
		o.mu.Lock()
		o.terminal = v2peer.NewReceiverSignalingAdmittedTermination(o.binding)
		o.mu.Unlock()
		close(o.done)
	})
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.terminal
}
func (o *supervisionStubOp) Terminate(context.Context) v2peer.ReceiverSignalingTermination {
	o.once.Do(func() {
		o.mu.Lock()
		o.terminal = v2peer.NewReceiverSignalingLocalTermination(o.binding, nil)
		o.mu.Unlock()
		close(o.done)
	})
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.terminal
}

type supervisionStubSignaling struct {
	mismatchAnswer bool
}

func (s supervisionStubSignaling) OpenPeerOperation(
	_ context.Context,
	binding v2peer.ReceiverSignalingOperationBinding,
	offerBody []byte,
) (v2peer.ReceiverSignalingOperation, error) {
	offer, err := v2signal.DecodeOffer(offerBody)
	if err != nil {
		return nil, err
	}
	answerBinding := offer.Binding
	if s.mismatchAnswer {
		answerBinding.AttemptID[0] ^= 0xff
	}
	answerBody, err := v2signal.EncodeAnswer(v2signal.Answer{Binding: answerBinding, SDP: "v=0\r\n"})
	if err != nil {
		return nil, err
	}
	op := &supervisionStubOp{
		binding:  binding,
		controls: make(chan v2peer.ReceiverControl, 1),
		done:     make(chan struct{}),
	}
	op.controls <- supervisionStubControl{kind: protocolsession.MessagePeerAnswer, body: answerBody}
	return op, nil
}

type supervisionStubLanes struct {
	lane     session.LaneIdentity
	onAttach func(session.LaneIdentity, protocolsession.FrameChannel)
	onDetach func(session.LaneIdentity) bool
}

func (l supervisionStubLanes) RequestLane(context.Context, uint32) (protocolsession.LaneGrant, error) {
	return protocolsession.LaneGrant{
		LaneID: l.lane.ID, LaneEpoch: l.lane.Epoch, OperationID: protocolsession.OperationID(8),
	}, nil
}
func (l supervisionStubLanes) AttachLane(
	_ context.Context,
	grant protocolsession.LaneGrant,
	channel protocolsession.FrameChannel,
	_ transferlanes.Route,
) (receiversession.LaneAdmissionResult, error) {
	if l.onAttach != nil {
		l.onAttach(l.lane, channel)
	}
	return receiversession.LaneAdmissionResult{
		GrantOperationID: grant.OperationID,
		Lane:             l.lane,
		Disposition:      receiversession.LaneAdmissionAccepted,
		LaneInstallation: receiversession.LaneInstalled,
	}, nil
}
func (l supervisionStubLanes) DetachLane(lane session.LaneIdentity) bool {
	if l.onDetach != nil {
		return l.onDetach(lane)
	}
	return false
}

func runStubReceiverAttemptOutcome(t *testing.T, mismatchAnswer bool) v2peer.ReceiverAttemptOutcome {
	t.Helper()
	if mismatchAnswer {
		return cachedUnsafeOutcome
	}
	return cachedAdmittedOutcome
}

type supervisionLaneOwner struct {
	lanes    *transferlanes.Set
	mu       sync.Mutex
	done     map[session.LaneIdentity]chan struct{}
	detached []session.LaneIdentity
}

func newSupervisionLaneOwner(t *testing.T, id protocolsession.ProtocolSessionID) *supervisionLaneOwner {
	t.Helper()
	set, err := transferlanes.New(transferlanes.Config{ProtocolSessionID: id})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { set.Close() })
	return &supervisionLaneOwner{
		lanes: set,
		done:  make(map[session.LaneIdentity]chan struct{}),
	}
}

func (owner *supervisionLaneOwner) LaneSet() *transferlanes.Set { return owner.lanes }

func (owner *supervisionLaneOwner) attach(lane session.LaneIdentity) chan struct{} {
	owner.mu.Lock()
	defer owner.mu.Unlock()
	ch := make(chan struct{})
	owner.done[lane] = ch
	return ch
}

func (owner *supervisionLaneOwner) lose(lane session.LaneIdentity) {
	owner.mu.Lock()
	ch, ok := owner.done[lane]
	if ok {
		delete(owner.done, lane)
		close(ch)
	}
	owner.mu.Unlock()
}

func (owner *supervisionLaneOwner) DetachLane(lane session.LaneIdentity) bool {
	owner.mu.Lock()
	owner.detached = append(owner.detached, lane)
	if ch, ok := owner.done[lane]; ok {
		delete(owner.done, lane)
		close(ch)
	}
	owner.mu.Unlock()
	return owner.lanes.Remove(transferlanes.Identity(lane))
}

func (owner *supervisionLaneOwner) UsableLaneDone(lane session.LaneIdentity) (<-chan struct{}, bool) {
	owner.mu.Lock()
	defer owner.mu.Unlock()
	ch, ok := owner.done[lane]
	return ch, ok
}

func TestPathSupervisesAdmittedLaneViaUsableLaneDoneAfterAttemptExits(t *testing.T) {
	admittedOutcome := runStubReceiverAttemptOutcome(t, false)
	if !admittedOutcome.Admitted() {
		t.Fatalf("stub admitted outcome = %+v, want Admitted", admittedOutcome)
	}
	synctest.Test(t, func(t *testing.T) {
		sessionID := protocolsession.ProtocolSessionID{31}
		lanes := newSupervisionLaneOwner(t, sessionID)
		owner, err := newTestPeerSet(t, Config{})
		if err != nil {
			t.Fatal(err)
		}
		var starts atomic.Int32
		bindings := make(chan v2signal.Binding, 4)
		path, err := owner.Open(t.Context(), PathConfig{
			SessionID: sessionID,
			Demand:    ContentDemand,
			Content:   lanes,
			Start: func(_ context.Context, binding v2signal.Binding) (Attempt, error) {
				seq := starts.Add(1)
				lane := session.LaneIdentity{ID: 4, Epoch: uint32(seq)}
				lanes.attach(lane)
				attempt := newSelfExitingAttempt(lane, admittedOutcome)
				_ = attempt.Close()
				bindings <- binding
				return attempt, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer path.Close()

		<-path.Ready()
		first := receive(t, bindings)
		synctest.Wait()

		lane, ok := path.Lane()
		if !ok || lane != (session.LaneIdentity{ID: 4, Epoch: 1}) {
			t.Fatalf("admitted lane after attempt exit = %+v, %v", lane, ok)
		}
		if starts.Load() != 1 {
			t.Fatalf("attempt starts after attempt exit = %d, want 1", starts.Load())
		}

		lanes.lose(lane)
		synctest.Wait()
		second := receive(t, bindings)
		if second.PeerPathID != first.PeerPathID || second.AttemptSequence <= first.AttemptSequence {
			t.Fatalf("replacement binding = %+v, initial = %+v", second, first)
		}
		synctest.Wait()
		replacement, ok := path.Lane()
		if !ok || replacement != (session.LaneIdentity{ID: 4, Epoch: 2}) {
			t.Fatalf("replacement lane = %+v, %v", replacement, ok)
		}
	})
}

func TestPathAdmitsSingleSettlementAttempt(t *testing.T) {
	admittedOutcome := runStubReceiverAttemptOutcome(t, false)
	synctest.Test(t, func(t *testing.T) {
		for iter := range 20 {
			sessionID := protocolsession.ProtocolSessionID{byte(40 + iter)}
			lanes := newSupervisionLaneOwner(t, sessionID)
			owner, err := newTestPeerSet(t, Config{})
			if err != nil {
				t.Fatal(err)
			}
			var starts atomic.Int32
			lane := session.LaneIdentity{ID: 9, Epoch: 1}
			path, err := owner.Open(t.Context(), PathConfig{
				SessionID: sessionID,
				Demand:    ContentDemand,
				Content:   lanes,
				Start: func(_ context.Context, _ v2signal.Binding) (Attempt, error) {
					starts.Add(1)
					lanes.attach(lane)
					attempt := newSelfExitingAttempt(lane, admittedOutcome)
					_ = attempt.Close()
					return attempt, nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			<-path.Ready()
			synctest.Wait()
			active, ok := path.Lane()
			if !ok || active != lane || starts.Load() != 1 {
				_ = path.Close()
				t.Fatalf("iter %d: single-settlement admission misclassified: lane=%+v ok=%v starts=%d",
					iter, active, ok, starts.Load())
			}
			_ = path.Close()
		}
	})
}

func TestPathTearsDownSessionWhenAttemptSettlesSessionUnsafe(t *testing.T) {
	unsafeOutcome := runStubReceiverAttemptOutcome(t, true)
	if !unsafeOutcome.RequiresSessionClose() {
		t.Fatalf("stub unsafe outcome = %+v, want RequiresSessionClose", unsafeOutcome)
	}
	synctest.Test(t, func(t *testing.T) {
		sessionID := protocolsession.ProtocolSessionID{33}
		lanes := newSupervisionLaneOwner(t, sessionID)
		owner, err := newTestPeerSet(t, Config{})
		if err != nil {
			t.Fatal(err)
		}
		releaseUnsafe := make(chan struct{})
		path, err := owner.Open(t.Context(), PathConfig{
			SessionID: sessionID,
			Demand:    ContentDemand,
			Content:   lanes,
			Start: func(_ context.Context, _ v2signal.Binding) (Attempt, error) {
				attempt := newSelfExitingAttempt(session.LaneIdentity{}, unsafeOutcome)
				go func() {
					<-releaseUnsafe
					_ = attempt.Close()
				}()
				return attempt, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer path.Close()

		close(releaseUnsafe)
		<-path.Done()
		select {
		case <-path.Ready():
			t.Fatal("SessionUnsafe attempt closed Path.Ready")
		default:
		}
		result := path.Result()
		outcome, hasOutcome := result.AttemptOutcome()
		if result.Scope != protocolsession.PeerFailureSessionTerminal ||
			!hasOutcome || !outcome.RequiresSessionClose() {
			t.Fatalf("unsafe path result = %+v outcome = %+v (has=%v)", result, outcome, hasOutcome)
		}
	})
}

func TestPeerSetOpenRejectsNilContent(t *testing.T) {
	owner, err := newTestPeerSet(t, Config{})
	if err != nil {
		t.Fatal(err)
	}
	var starts atomic.Int32
	_, err = owner.Open(t.Context(), PathConfig{
		Demand: ContentDemand,
		Start: func(context.Context, v2signal.Binding) (Attempt, error) {
			starts.Add(1)
			return newAttempt(), nil
		},
	})
	if !errors.Is(err, ErrConfig) {
		t.Fatalf("Open(Content=nil) err = %v, want %v", err, ErrConfig)
	}
	if starts.Load() != 0 {
		t.Fatalf("Open(Content=nil) started %d attempts, want 0", starts.Load())
	}
}

func TestOpenReceiverSessionRejectsNilLanes(t *testing.T) {
	factory := newTestReceiverFactory(t, newClock())
	_, err := OpenReceiverSession(t.Context(), Config{}, ReceiverConfig{
		Factory:   factory,
		Signaling: blockingReceiverSignaling{},
		Demand:    ContentDemand,
	})
	if !errors.Is(err, ErrConfig) {
		t.Fatalf("OpenReceiverSession(Lanes=nil) err = %v, want %v", err, ErrConfig)
	}
}

func TestPathSupervisionFailsClosedWithoutContentOwner(t *testing.T) {
	admittedOutcome := runStubReceiverAttemptOutcome(t, false)
	if !admittedOutcome.Admitted() {
		t.Fatalf("stub admitted outcome = %+v, want Admitted", admittedOutcome)
	}
	synctest.Test(t, func(t *testing.T) {
		owner, err := newTestPeerSet(t, Config{})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var starts atomic.Int32
		path := &Path{
			owner:  owner,
			slot:   testPeerSlot(t),
			key:    pathKey{session: protocolsession.ProtocolSessionID{34}, path: v2signal.PeerPathID{1}},
			ctx:    ctx,
			cancel: cancel,
			demand: ContentDemand,
			config: PathConfig{
				Demand: ContentDemand,
				Start: func(_ context.Context, _ v2signal.Binding) (Attempt, error) {
					starts.Add(1)
					attempt := newSelfExitingAttempt(session.LaneIdentity{ID: 7, Epoch: 1}, admittedOutcome)
					_ = attempt.Close()
					return attempt, nil
				},
			},
			wake:            make(chan struct{}, 1),
			resourceChanges: make(chan struct{}, 1),
			done:            make(chan struct{}),
			ready:           make(chan struct{}),
		}
		go path.run()
		<-path.Done()
		result := path.Result()
		if result.Scope != protocolsession.PeerFailurePathTerminal || !errors.Is(result.Cause, ErrConfig) {
			t.Fatalf("path result without Content = %+v, want PathTerminal + ErrConfig", result)
		}
		if got := starts.Load(); got != 1 {
			t.Fatalf("starts without Content = %d, want 1 (no spin retry)", got)
		}
	})
}

func newSupervisionStubReceiverFactory(t *testing.T) *v2peer.ReceiverFactory {
	t.Helper()
	clock := newClock()
	native := newTestNative(t, nativepeer.Config{
		Monitor:      networkstate.NewMonitor(fakeNetwork{}, time.Nanosecond),
		Now:          clock.Now,
		Reachability: reachability.New(reachability.Config{Now: clock.Now}),
	})
	t.Cleanup(func() { _ = native.Close(context.Background()) })
	factory, err := v2peer.NewReceiverFactory(v2peer.ReceiverFactoryConfig{
		Native: native,
		PeerConnections: v2peer.ReceiverPeerConnectionFactoryFunc(func(pion.Configuration) (v2peer.ReceiverPeerConnection, error) {
			return &supervisionStubPeer{}, nil
		}),
		DataChannels: v2peer.DataChannelAdapterFunc(func(*pion.DataChannel) (v2peer.PeerDataChannel, error) {
			return newSupervisionStubChannel(true), nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	return factory
}

func assertWeakAttemptCollected(t *testing.T, weakAttempt weak.Pointer[v2peer.ReceiverAttempt]) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		runtime.GC()
		if weakAttempt.Value() == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("ReceiverAttempt remained reachable while supervising admitted lane")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestPathReleasesReceiverAttemptMemoryAfterAdmission(t *testing.T) {
	factory := newSupervisionStubReceiverFactory(t)
	sessionID := protocolsession.ProtocolSessionID{61}
	lanes := newSupervisionLaneOwner(t, sessionID)
	owner, err := New(Config{})
	if err != nil {
		t.Fatal(err)
	}
	lane := session.LaneIdentity{ID: 11, Epoch: 1}
	var admittedTransport protocolsession.FrameChannel
	var transportMu sync.Mutex
	weakCh := make(chan weak.Pointer[v2peer.ReceiverAttempt], 1)
	path, err := owner.Open(t.Context(), PathConfig{
		SessionID: sessionID,
		Demand:    ContentDemand,
		Content:   lanes,
		Start: func(ctx context.Context, binding v2signal.Binding) (Attempt, error) {
			attempt, startErr := factory.StartBinding(
				ctx,
				supervisionStubSignaling{},
				supervisionStubLanes{
					lane: lane,
					onAttach: func(id session.LaneIdentity, channel protocolsession.FrameChannel) {
						lanes.attach(id)
						transportMu.Lock()
						admittedTransport = channel
						transportMu.Unlock()
					},
					onDetach: lanes.DetachLane,
				},
				binding,
			)
			if startErr != nil {
				return nil, startErr
			}
			weakCh <- weak.Make(attempt)
			return attempt, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer path.Close()

	<-path.Ready()
	weakAttempt := <-weakCh

	assertWeakAttemptCollected(t, weakAttempt)

	active, ok := path.Lane()
	if !ok || active != lane {
		t.Fatalf("admitted lane after ReceiverAttempt GC = %+v, %v", active, ok)
	}
	transportMu.Lock()
	keptTransport := admittedTransport
	transportMu.Unlock()
	if keptTransport == nil {
		t.Fatal("expected admitted transport to stay live")
	}
	runtime.KeepAlive(keptTransport)

	_ = path.Close()
	if _, usable := lanes.UsableLaneDone(lane); usable {
		t.Fatal("closing path did not detach admitted lane after releasing ReceiverAttempt")
	}
}

func TestTURNLegReleasesReceiverAttemptMemoryAfterAdmission(t *testing.T) {
	factory := newSupervisionStubReceiverFactory(t)
	owner, err := New(Config{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	receiver := &ReceiverSession{owner: owner, ctx: ctx, cancel: cancel}
	runtimeStub := &turnTestRuntime{
		lanes:    make(map[session.LaneIdentity]*turnTestLane),
		requests: make(chan protocolsession.TURNDemand, 4),
	}
	manager := newTURNManager(receiver, runtimeStub, nil)
	lane := session.LaneIdentity{ID: 12, Epoch: 1}
	var admittedTransport protocolsession.FrameChannel
	var transportMu sync.Mutex
	weakCh := make(chan weak.Pointer[v2peer.ReceiverAttempt], 1)
	manager.negotiate = func(ctx context.Context, binding v2signal.Binding, _ protocolsession.TURNGrant) (Attempt, error) {
		binding.Purpose = v2signal.InitialConnectivity
		attempt, startErr := factory.StartBinding(
			ctx,
			supervisionStubSignaling{},
			supervisionStubLanes{
				lane: lane,
				onAttach: func(id session.LaneIdentity, channel protocolsession.FrameChannel) {
					runtimeStub.attach(id)
					transportMu.Lock()
					admittedTransport = channel
					transportMu.Unlock()
				},
				onDetach: runtimeStub.DetachLane,
			},
			binding,
		)
		if startErr != nil {
			return nil, startErr
		}
		weakCh <- weak.Make(attempt)
		return attempt, nil
	}
	var slots peerslot.Pool
	lease, err := slots.Acquire()
	if err != nil {
		t.Fatal(err)
	}
	leg := &turnLeg{slot: lease}
	defer leg.close()

	grant := protocolsession.TURNGrant{
		ServiceID:  "home",
		GrantID:    protocolsession.TURNGrantID{1},
		ValidForMS: 60_000, RenewAfterMS: 45_000,
	}
	manager.start(time.Now(), leg, grant)

	<-leg.ready
	weakAttempt := <-weakCh

	assertWeakAttemptCollected(t, weakAttempt)

	if _, usable := runtimeStub.UsableLaneDone(lane); !usable {
		t.Fatal("TURN lane became unusable after ReceiverAttempt GC")
	}
	transportMu.Lock()
	keptTransport := admittedTransport
	transportMu.Unlock()
	if keptTransport == nil {
		t.Fatal("expected admitted TURN transport to stay live")
	}
	runtime.KeepAlive(keptTransport)

	leg.retire()
	if _, usable := runtimeStub.UsableLaneDone(lane); usable {
		t.Fatal("retiring TURN leg did not detach admitted lane after releasing ReceiverAttempt")
	}
}

func TestPathAdmissionDoesNotCancelAttemptContextWhenDeadlineRacesDone(t *testing.T) {
	admittedOutcome := runStubReceiverAttemptOutcome(t, false)
	synctest.Test(t, func(t *testing.T) {
		var admittedWins, deadlineWins int
		for iter := range 32 {
			clock := newClock()
			sessionID := protocolsession.ProtocolSessionID{byte(90 + iter)}
			lanes := newSupervisionLaneOwner(t, sessionID)
			owner, err := newTestPeerSet(t, Config{Clock: clock})
			if err != nil {
				t.Fatal(err)
			}
			lane := session.LaneIdentity{ID: 12, Epoch: 1}
			started := make(chan struct{})
			var attemptCtx context.Context
			var attempt *selfExitingAttempt
			path, err := owner.Open(t.Context(), PathConfig{
				SessionID:  sessionID,
				Demand:     ContentDemand,
				WavePolicy: WaveSinglePerNetwork,
				Content:    lanes,
				Start: func(ctx context.Context, _ v2signal.Binding) (Attempt, error) {
					attemptCtx = ctx
					lanes.attach(lane)
					attempt = newSelfExitingAttempt(lane, admittedOutcome)
					close(started)
					return attempt, nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			attemptTimer := nextTimer(t, clock, DefaultAttemptBudget)
			<-started
			synctest.Wait()

			// Fire both admitted Done and the enclosing attempt deadline simultaneously.
			// Whichever branch wins awaitAttemptAdmission must stay consistent:
			// admitting the lane must never leave attemptCtx canceled.
			_ = attempt.Close()
			attemptTimer.fire(clock.Now())
			synctest.Wait()

			select {
			case <-path.Ready():
				admittedWins++
				if err := attemptCtx.Err(); err != nil {
					_ = path.Close()
					t.Fatalf("iter %d: Path admitted lane while attempt context was already canceled: %v", iter, err)
				}
				if active, ok := path.Lane(); !ok || active != lane {
					_ = path.Close()
					t.Fatalf("iter %d: active lane = %+v, %v, want %+v", iter, active, ok, lane)
				}
			default:
				deadlineWins++
				if attemptCtx.Err() == nil {
					_ = path.Close()
					t.Fatalf("iter %d: deadline won without canceling attempt context", iter)
				}
				if _, usable := lanes.UsableLaneDone(lane); usable {
					_ = path.Close()
					t.Fatalf("iter %d: deadline loss left lane attached", iter)
				}
			}
			_ = path.Close()
		}
		if admittedWins == 0 && deadlineWins == 0 {
			t.Fatal("no race iterations completed")
		}
	})
}

func TestPathDoesNotPublishReadyWhenClosedAsAdmittedAttemptFinishes(t *testing.T) {
	admittedOutcome := runStubReceiverAttemptOutcome(t, false)
	t.Run("awaitAttemptAdmission rechecks canceled context and cleared demand on Done", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			stop func(context.CancelFunc, *Path)
		}{
			{
				name: "context canceled",
				stop: func(cancel context.CancelFunc, _ *Path) { cancel() },
			},
			{
				name: "demand cleared",
				stop: func(_ context.CancelFunc, path *Path) { _ = path.SetDemand(NoDemand) },
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				for iter := range 64 {
					sessionID := protocolsession.ProtocolSessionID{byte(130 + iter)}
					lanes := newSupervisionLaneOwner(t, sessionID)
					lane := session.LaneIdentity{ID: 15, Epoch: 1}
					lanes.attach(lane)
					attempt := newSelfExitingAttempt(lane, admittedOutcome)
					_ = attempt.Close()

					ctx, cancel := context.WithCancel(t.Context())
					path := &Path{
						ctx:    ctx,
						cancel: cancel,
						demand: ContentDemand,
						config: PathConfig{Demand: ContentDemand, Content: lanes},
						wake:   make(chan struct{}, 1),
						done:   make(chan struct{}),
						ready:  make(chan struct{}),
					}
					tc.stop(cancel, path)

					// Both <-done and owner shutdown are already ready before select.
					_, result, admitted := path.awaitAttemptAdmission(attempt, func() {}, nil, func() {}, func() {})
					cancel()
					if admitted || !result.Stopped {
						t.Fatalf("iter %d: awaitAttemptAdmission = (admitted=%v, result=%+v), want (false, Stopped=true)",
							iter, admitted, result)
					}
					path.closeAttempt(attempt)
					if _, usable := lanes.UsableLaneDone(lane); usable {
						t.Fatalf("iter %d: closeAttempt left admitted lane attached", iter)
					}
				}
			})
		}
	})

	t.Run("path run with cleared demand and pre-admitted attempt emits no ready or trace", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			for iter := range 32 {
				sessionID := protocolsession.ProtocolSessionID{byte(196 + iter)}
				lanes := newSupervisionLaneOwner(t, sessionID)
				stream, err := diag.NewStream(16, nil)
				if err != nil {
					t.Fatal(err)
				}
				owner, err := newTestPeerSet(t, Config{})
				if err != nil {
					t.Fatal(err)
				}
				lane := session.LaneIdentity{ID: 16, Epoch: 1}
				var pathRef atomic.Pointer[Path]
				readyToStart := make(chan struct{})
				path, err := owner.Open(t.Context(), PathConfig{
					Trace:     stream.Sink(),
					SessionID: sessionID,
					Demand:    ContentDemand,
					Content:   lanes,
					Start: func(_ context.Context, _ v2signal.Binding) (Attempt, error) {
						<-readyToStart
						lanes.attach(lane)
						attempt := newSelfExitingAttempt(lane, admittedOutcome)
						_ = attempt.Close()
						_ = pathRef.Load().SetDemand(NoDemand)
						return attempt, nil
					},
				})
				if err != nil {
					t.Fatal(err)
				}
				pathRef.Store(path)
				close(readyToStart)
				<-path.Done()

				select {
				case <-path.Ready():
					t.Fatalf("iter %d: stopped Path published Ready", iter)
				default:
				}
				if _, usable := lanes.UsableLaneDone(lane); usable {
					t.Fatalf("iter %d: stopped Path left admitted lane attached", iter)
				}
				if result := path.Result(); !result.Stopped {
					t.Fatalf("iter %d: stopped Path result = %+v, want Stopped=true", iter, result)
				}
				if records := collectDirectTraceRecords(stream); len(records) != 0 {
					t.Fatalf("iter %d: stopped Path emitted %d direct trace records, want 0", iter, len(records))
				}
			}
		})
	})
}
