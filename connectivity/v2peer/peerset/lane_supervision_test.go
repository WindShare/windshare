package peerset

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	pion "github.com/pion/webrtc/v4"
	"github.com/windshare/windshare/connectivity/nativepeer"
	"github.com/windshare/windshare/connectivity/networkstate"
	"github.com/windshare/windshare/connectivity/reachability"
	"github.com/windshare/windshare/connectivity/v2peer"
	"github.com/windshare/windshare/connectivity/v2signal"
	framechannel "github.com/windshare/windshare/core/framechannel"
	"github.com/windshare/windshare/core/session"
	"github.com/windshare/windshare/core/session/protocolsession"
	receiversession "github.com/windshare/windshare/core/session/receiversession"
	transferlanes "github.com/windshare/windshare/core/transfer/lanes"
)

type selfExitingAttempt struct {
	ready, done chan struct{}
	once        sync.Once
	lane        session.LaneIdentity
	outcome     v2peer.ReceiverAttemptOutcome
}

func newSelfExitingAttempt(lane session.LaneIdentity, outcome v2peer.ReceiverAttemptOutcome) *selfExitingAttempt {
	return &selfExitingAttempt{
		ready:   make(chan struct{}),
		done:    make(chan struct{}),
		lane:    lane,
		outcome: outcome,
	}
}

func (a *selfExitingAttempt) Ready() <-chan struct{}                 { return a.ready }
func (a *selfExitingAttempt) Done() <-chan struct{}                  { return a.done }
func (a *selfExitingAttempt) Lane() (session.LaneIdentity, bool)     { return a.lane, a.lane.ID != 0 }
func (a *selfExitingAttempt) Outcome() v2peer.ReceiverAttemptOutcome { return a.outcome }
func (a *selfExitingAttempt) Err() error                             { return a.outcome.RetainedCause() }
func (a *selfExitingAttempt) Close() error {
	a.once.Do(func() { close(a.done) })
	return nil
}

type supervisionStubPeer struct {
	local *pion.SessionDescription
}

func (*supervisionStubPeer) OnICECandidate(func(*pion.ICECandidate))                {}
func (*supervisionStubPeer) OnConnectionStateChange(func(pion.PeerConnectionState)) {}
func (*supervisionStubPeer) OnDataChannel(func(*pion.DataChannel))                  {}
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
	lane session.LaneIdentity
}

func (l supervisionStubLanes) RequestLane(context.Context, uint32) (protocolsession.LaneGrant, error) {
	return protocolsession.LaneGrant{
		LaneID: l.lane.ID, LaneEpoch: l.lane.Epoch, OperationID: protocolsession.OperationID(8),
	}, nil
}
func (l supervisionStubLanes) AttachLane(
	_ context.Context,
	grant protocolsession.LaneGrant,
	_ protocolsession.FrameChannel,
	_ transferlanes.Route,
) (receiversession.LaneAdmissionResult, error) {
	return receiversession.LaneAdmissionResult{
		GrantOperationID: grant.OperationID,
		Lane:             l.lane,
		Disposition:      receiversession.LaneAdmissionAccepted,
		LaneInstallation: receiversession.LaneInstalled,
	}, nil
}

func runStubReceiverAttemptOutcome(t *testing.T, mismatchAnswer bool) v2peer.ReceiverAttemptOutcome {
	t.Helper()
	clock := newClock()
	native := newTestNative(t, nativepeer.Config{
		Monitor:      networkstate.NewMonitor(fakeNetwork{}, time.Nanosecond),
		Now:          clock.Now,
		Reachability: reachability.New(reachability.Config{Now: clock.Now}),
	})
	defer native.Close(context.Background())
	factory, err := v2peer.NewReceiverFactory(v2peer.ReceiverFactoryConfig{
		Native: native,
		PeerConnections: v2peer.ReceiverPeerConnectionFactoryFunc(func(pion.Configuration) (v2peer.ReceiverPeerConnection, error) {
			return &supervisionStubPeer{}, nil
		}),
		DataChannels: v2peer.DataChannelAdapterFunc(func(*pion.DataChannel) (v2peer.PeerDataChannel, error) {
			return newSupervisionStubChannel(!mismatchAnswer), nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	binding := v2signal.Binding{
		PeerPathID:      v2signal.PeerPathID{1},
		AttemptID:       v2signal.AttemptID{2},
		AttemptSequence: 1,
		Purpose:         v2signal.InitialConnectivity,
	}
	attempt, err := factory.StartBinding(
		context.Background(),
		supervisionStubSignaling{mismatchAnswer: mismatchAnswer},
		supervisionStubLanes{lane: session.LaneIdentity{ID: 5, Epoch: 1}},
		binding,
	)
	if err != nil {
		t.Fatal(err)
	}
	<-attempt.Done()
	return attempt.Outcome()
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
				close(attempt.ready)
				go func() {
					_ = attempt.Close()
				}()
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

func TestPathHandlesFastReadyAndDoneRaceAsAdmission(t *testing.T) {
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
					// Pre-close both Ready and Done before returning so select sees both ready.
					close(attempt.ready)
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
				t.Fatalf("iter %d: fast Ready+Done race misclassified: lane=%+v ok=%v starts=%d",
					iter, active, ok, starts.Load())
			}
			_ = path.Close()
		}
	})
}

func TestPathTearsDownSessionWhenExitedAttemptRecordsSessionUnsafe(t *testing.T) {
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
		lane := session.LaneIdentity{ID: 6, Epoch: 1}
		path, err := owner.Open(t.Context(), PathConfig{
			SessionID: sessionID,
			Demand:    ContentDemand,
			Content:   lanes,
			Start: func(_ context.Context, _ v2signal.Binding) (Attempt, error) {
				lanes.attach(lane)
				attempt := newSelfExitingAttempt(lane, unsafeOutcome)
				close(attempt.ready)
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

		<-path.Ready()
		if active, ok := path.Lane(); !ok || active != lane {
			t.Fatalf("active lane = %+v, %v", active, ok)
		}

		close(releaseUnsafe)
		<-path.Done()
		result := path.Result()
		outcome, hasOutcome := result.AttemptOutcome()
		if result.Scope != protocolsession.PeerFailureSessionTerminal ||
			!hasOutcome || !outcome.RequiresSessionClose() {
			t.Fatalf("raced unsafe path result = %+v outcome = %+v (has=%v)", result, outcome, hasOutcome)
		}
		if _, usable := lanes.UsableLaneDone(lane); usable {
			t.Fatal("session-unsafe outcome did not detach the admitted lane")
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
					close(attempt.ready)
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
