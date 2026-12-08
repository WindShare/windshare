package v2peer_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	pion "github.com/pion/webrtc/v4"
	"github.com/windshare/windshare/connectivity/v2peer"
	"github.com/windshare/windshare/connectivity/v2signal"
	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/content"
	"github.com/windshare/windshare/core/framechannel"
	"github.com/windshare/windshare/core/liveshare"
	"github.com/windshare/windshare/core/session/contentflow"
	"github.com/windshare/windshare/core/session/peerslot"
	"github.com/windshare/windshare/core/session/sendersession"
	transferlanes "github.com/windshare/windshare/core/transfer/lanes"
	"github.com/windshare/windshare/internal/testloopback"
	"github.com/windshare/windshare/osfs"
	transportwebrtc "github.com/windshare/windshare/transport/webrtc"
)

type memoryPipe struct {
	mu     sync.Mutex
	inbox  [2]chan framechannel.Frame
	closed [2]bool
}

type memoryRelayChannel struct {
	pipe  *memoryPipe
	index int
}

func newMemoryRelayPair() (*memoryRelayChannel, *memoryRelayChannel) {
	pipe := &memoryPipe{
		inbox: [2]chan framechannel.Frame{
			make(chan framechannel.Frame, 256),
			make(chan framechannel.Frame, 256),
		},
	}
	return &memoryRelayChannel{pipe: pipe, index: 0}, &memoryRelayChannel{pipe: pipe, index: 1}
}

func (c *memoryRelayChannel) Send(ctx context.Context, frame framechannel.Frame) error {
	if err := ctx.Err(); err != nil {
		return framechannel.RejectSend(err)
	}
	c.pipe.mu.Lock()
	defer c.pipe.mu.Unlock()
	target := 1 - c.index
	if c.pipe.closed[c.index] || c.pipe.closed[target] {
		return io.ErrClosedPipe
	}
	c.pipe.inbox[target] <- bytes.Clone(frame)
	return nil
}

func (c *memoryRelayChannel) SendTerminal(ctx context.Context, frame framechannel.Frame) error {
	return c.Send(ctx, frame)
}

func (c *memoryRelayChannel) Recv() <-chan framechannel.Frame { return c.pipe.inbox[c.index] }

func (c *memoryRelayChannel) State() framechannel.ChannelState {
	c.pipe.mu.Lock()
	defer c.pipe.mu.Unlock()
	if c.pipe.closed[c.index] {
		return framechannel.Closed
	}
	return framechannel.Open
}

func (c *memoryRelayChannel) Close() error {
	c.pipe.mu.Lock()
	if !c.pipe.closed[c.index] {
		c.pipe.closed[c.index] = true
		close(c.pipe.inbox[c.index])
	}
	c.pipe.mu.Unlock()
	return nil
}

type sendCapacitySaturator struct {
	channels []*transportwebrtc.Channel
	raws     []*pion.DataChannel
	probe    *transportwebrtc.Channel
	probeRaw *pion.DataChannel
	entered  []chan struct{}
	release  chan struct{}
	once     sync.Once
}

func newSendCapacitySaturator(t *testing.T, loopback *testloopback.Fixture, sends *transportwebrtc.SendCapacity) *sendCapacitySaturator {
	t.Helper()
	const saturatorChannels = 5
	leftPeer, err := loopback.NewPionAPI().NewPeerConnection(pion.Configuration{})
	if err != nil {
		t.Fatalf("create saturator left peer: %v", err)
	}
	rightPeer, err := loopback.NewPionAPI().NewPeerConnection(pion.Configuration{})
	if err != nil {
		_ = leftPeer.Close()
		t.Fatalf("create saturator right peer: %v", err)
	}

	sat := &sendCapacitySaturator{
		channels: make([]*transportwebrtc.Channel, saturatorChannels),
		raws:     make([]*pion.DataChannel, saturatorChannels),
		entered:  make([]chan struct{}, saturatorChannels),
		release:  make(chan struct{}),
	}
	for i := range saturatorChannels {
		sat.entered[i] = make(chan struct{})
	}
	t.Cleanup(func() {
		sat.once.Do(func() { close(sat.release) })
		if sat.probe != nil {
			_ = sat.probe.Close()
		}
		for _, ch := range sat.channels {
			if ch != nil {
				_ = ch.Close()
			}
		}
		_ = leftPeer.Close()
		_ = rightPeer.Close()
	})

	var remoteMu sync.Mutex
	remoteOpen := 0
	allRemoteOpen := make(chan struct{})
	var closeRemoteOnce sync.Once
	totalChannels := saturatorChannels + 1
	rightPeer.OnDataChannel(func(dc *pion.DataChannel) {
		var enteredOnce sync.Once
		dc.OnMessage(func(msg pion.DataChannelMessage) {
			if len(msg.Data) == 2 && msg.Data[0] == 0xfe {
				idx := int(msg.Data[1])
				enteredOnce.Do(func() {
					close(sat.entered[idx])
					<-sat.release
				})
			}
		})
		dc.OnOpen(func() {
			remoteMu.Lock()
			remoteOpen++
			if remoteOpen == totalChannels {
				closeRemoteOnce.Do(func() { close(allRemoteOpen) })
			}
			remoteMu.Unlock()
		})
	})

	for i := range saturatorChannels {
		raw, createErr := leftPeer.CreateDataChannel(transportwebrtc.ChannelLabel, transportwebrtc.DefaultDataChannelInit())
		if createErr != nil {
			t.Fatalf("create saturator dc %d: %v", i, createErr)
		}
		ch, wrapErr := transportwebrtc.NewChannelWithOptions(raw, transportwebrtc.ChannelOptions{SendCapacity: sends})
		if wrapErr != nil {
			t.Fatalf("wrap saturator dc %d: %v", i, wrapErr)
		}
		sat.raws[i] = raw
		sat.channels[i] = ch
	}
	probeRaw, err := leftPeer.CreateDataChannel(transportwebrtc.ChannelLabel, transportwebrtc.DefaultDataChannelInit())
	if err != nil {
		t.Fatalf("create probe dc: %v", err)
	}
	probeCh, err := transportwebrtc.NewChannelWithOptions(probeRaw, transportwebrtc.ChannelOptions{SendCapacity: sends})
	if err != nil {
		t.Fatalf("wrap probe dc: %v", err)
	}
	sat.probeRaw = probeRaw
	sat.probe = probeCh

	offer, err := leftPeer.CreateOffer(nil)
	if err != nil {
		t.Fatalf("create saturator offer: %v", err)
	}
	offerGather := pion.GatheringCompletePromise(leftPeer)
	if err := leftPeer.SetLocalDescription(offer); err != nil {
		t.Fatalf("set saturator local offer: %v", err)
	}
	<-offerGather
	if err := rightPeer.SetRemoteDescription(*leftPeer.LocalDescription()); err != nil {
		t.Fatalf("set saturator remote offer: %v", err)
	}
	answer, err := rightPeer.CreateAnswer(nil)
	if err != nil {
		t.Fatalf("create saturator answer: %v", err)
	}
	answerGather := pion.GatheringCompletePromise(rightPeer)
	if err := rightPeer.SetLocalDescription(answer); err != nil {
		t.Fatalf("set saturator local answer: %v", err)
	}
	<-answerGather
	if err := leftPeer.SetRemoteDescription(*rightPeer.LocalDescription()); err != nil {
		t.Fatalf("set saturator remote answer: %v", err)
	}

	deadline := time.After(v2PeerIntegrationTimeout)
	for _, ch := range sat.channels {
		select {
		case <-ch.Opened():
		case <-deadline:
			t.Fatal("timeout waiting for saturator DataChannel open")
		}
	}
	select {
	case <-sat.probe.Opened():
	case <-deadline:
		t.Fatal("timeout waiting for probe DataChannel open")
	}
	select {
	case <-allRemoteOpen:
	case <-deadline:
		t.Fatal("timeout waiting for remote saturator DataChannels open")
	}
	return sat
}

func (sat *sendCapacitySaturator) totalBuffered() uint64 {
	var total uint64
	for _, raw := range sat.raws {
		total += raw.BufferedAmount()
	}
	if sat.probeRaw != nil {
		total += sat.probeRaw.BufferedAmount()
	}
	return total
}

func (sat *sendCapacitySaturator) saturateBulkBudget(t *testing.T) {
	t.Helper()
	// Trigger and block each remote OnMessage handler so SCTP stops draining.
	for i, ch := range sat.channels {
		if err := ch.Send(context.Background(), framechannel.Frame{0xfe, byte(i)}); err != nil {
			t.Fatalf("trigger saturator %d: %v", i, err)
		}
		select {
		case <-sat.entered[i]:
		case <-time.After(v2PeerIntegrationTimeout):
			t.Fatalf("saturator %d remote handler did not enter", i)
		}
	}

	const (
		aggregateSendBytes      uint64 = 4 << 20
		aggregateControlReserve uint64 = 4 * framechannel.MaxFrameSize
		bulkLimit                      = aggregateSendBytes - aggregateControlReserve
		perChannelCap           uint64 = 900 * 1024
	)
	fullFrame := bytes.Repeat([]byte{0x5a}, framechannel.MaxFrameSize)
	probePayload := bytes.Repeat([]byte{0x33}, 64)
	fillDeadline := time.Now().Add(v2PeerIntegrationTimeout)
	next := 0
	for {
		for {
			buffered := sat.totalBuffered()
			if buffered+32 >= bulkLimit {
				break
			}
			if time.Now().After(fillDeadline) {
				t.Fatalf("timed out saturating SendCapacity: buffered=%d bulkLimit=%d", buffered, bulkLimit)
			}
			remaining := bulkLimit - buffered
			size := min(remaining, uint64(framechannel.MaxFrameSize))
			picked := -1
			for range len(sat.channels) {
				idx := next % len(sat.channels)
				next++
				if sat.raws[idx].BufferedAmount()+size <= perChannelCap {
					picked = idx
					break
				}
			}
			if picked < 0 {
				t.Fatalf("exhausted per-channel cap before saturating SendCapacity: buffered=%d", buffered)
			}
			sendCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			err := sat.channels[picked].Send(sendCtx, fullFrame[:size])
			cancel()
			if err != nil {
				t.Fatalf("saturator send (%d bytes, buffered=%d) failed: %v", size, buffered, err)
			}
		}

		// Prove that ordinary bulk Send is blocked on the shared SendCapacity while
		// the probe channel itself stays well below its per-channel high-water mark.
		if got := sat.probeRaw.BufferedAmount(); got >= perChannelCap {
			t.Fatalf("probe channel buffered=%d reached per-channel cap", got)
		}
		probeCtx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
		err := sat.probe.Send(probeCtx, probePayload)
		cancel()
		if errors.Is(err, context.DeadlineExceeded) {
			return
		}
		if err != nil {
			t.Fatalf("bulk probe Send failed unexpectedly: %v", err)
		}
		if time.Now().After(fillDeadline) {
			t.Fatalf("bulk Send kept passing under saturated SendCapacity (buffered=%d)", sat.totalBuffered())
		}
	}
}

func TestProductionWrappedWebRTCLaneUsesControlReserveUnderSaturatedSendCapacity(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	selected := filepath.Join(t.TempDir(), "control-reserve.txt")
	if err := os.WriteFile(selected, []byte("hello windshare"), 0o600); err != nil {
		t.Fatal(err)
	}
	pool, err := content.NewHandlePool(content.DefaultHandlePoolConfig())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := pool.Close(); err != nil {
			t.Errorf("close handle pool: %v", err)
		}
	})
	catalogBudget, err := catalog.NewBudgetAccount("test-process", catalog.DefaultProcessBudgetLimits())
	if err != nil {
		t.Fatal(err)
	}
	cacheBudget, err := contentflow.NewProcessCacheBudget(64 << 20)
	if err != nil {
		t.Fatal(err)
	}
	preparedSender, err := liveshare.PrepareSender(ctx, liveshare.SenderConfig{
		Relays:           []string{"ws://127.0.0.1:8484"},
		ChunkSize:        catalog.MinChunkSize,
		RevisionCapacity: pool,
		CatalogBudget:    catalogBudget,
		CacheBudget:      cacheBudget,
		Source: liveshare.FileSourceFactoryFunc(func(ctx context.Context, source liveshare.FileSourceContext) (liveshare.FileSource, error) {
			return osfs.NewSelectedFileSource(ctx, osfs.SelectedCatalogSourceConfig{
				Paths:         []string{selected},
				SyntheticRoot: source.SyntheticRoot,
				Identities:    osfs.CatalogIdentitySourceFunc(source.NewIdentity),
			})
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := preparedSender.Close(); err != nil {
			t.Errorf("close prepared sender: %v", err)
		}
	})
	receiveCapacity, err := liveshare.NewReceiveCapacity(liveshare.ReceiveCapacityLimits{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := receiveCapacity.Close(); err != nil {
			t.Errorf("close receive capacity: %v", err)
		}
	})
	preparedReceiver, err := liveshare.PrepareReceiver(liveshare.ReceiverConfig{
		Capacity:         receiveCapacity,
		Capability:       preparedSender.Capability(),
		DescriptorObject: preparedSender.Registration().Descriptor,
		PeerControls: v2signal.ReceiverControlValidator{
			MaximumCandidates: v2PeerIntegrationMaxCandidates,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(preparedReceiver.Close)

	loopback := testloopback.New(t)
	sends := transportwebrtc.NewSendCapacity()
	wrapChannel := v2peer.DataChannelAdapterFunc(func(dc *pion.DataChannel) (v2peer.PeerDataChannel, error) {
		return transportwebrtc.NewChannelWithOptions(dc, transportwebrtc.ChannelOptions{SendCapacity: sends})
	})

	senderPeerFactory, err := v2peer.NewFactory(v2peer.Config{
		Native:            newCapacityNative(t),
		Configuration:     pion.Configuration{},
		NegotiationBudget: v2PeerIntegrationTimeout,
		AdmissionBudget:   v2PeerIntegrationTimeout,
		MaxCandidates:     v2PeerIntegrationMaxCandidates,
		DataChannels:      wrapChannel,
		PeerConnections: v2peer.PeerConnectionFactoryFunc(func(cfg pion.Configuration) (v2peer.PeerConnection, error) {
			return loopback.NewPionAPI().NewPeerConnection(cfg)
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	receiverPeerFactory, err := v2peer.NewReceiverFactory(v2peer.ReceiverFactoryConfig{
		Native:            newCapacityNative(t),
		Configuration:     pion.Configuration{},
		NegotiationBudget: v2PeerIntegrationTimeout,
		AdmissionBudget:   v2PeerIntegrationTimeout,
		MaxCandidates:     v2PeerIntegrationMaxCandidates,
		DataChannels:      wrapChannel,
		PeerConnections: v2peer.ReceiverPeerConnectionFactoryFunc(func(cfg pion.Configuration) (v2peer.ReceiverPeerConnection, error) {
			return loopback.NewPionAPI().NewPeerConnection(cfg)
		}),
	})
	if err != nil {
		t.Fatal(err)
	}

	runtimeFactory, err := preparedSender.NewRuntimeFactory(liveshare.RuntimeFactoryConfig{
		TerminalConnectivity: sendersession.TerminalConnectivityFuncs{
			CleanupFunc: func(context.Context) error { return nil },
		},
		PeerHandlers: senderPeerFactory,
	})
	if err != nil {
		t.Fatal(err)
	}

	initialSender, initialReceiver := newMemoryRelayPair()
	t.Cleanup(func() {
		_ = initialSender.Close()
		_ = initialReceiver.Close()
	})
	type acceptResult struct {
		runtime *sendersession.Runtime
		err     error
	}
	accepted := make(chan acceptResult, 1)
	go func() {
		rt, acceptErr := runtimeFactory.Accept(ctx, initialSender)
		accepted <- acceptResult{runtime: rt, err: acceptErr}
	}()
	receiverRuntime, err := preparedReceiver.Connect(ctx, initialReceiver, transferlanes.RouteRelay)
	if err != nil {
		t.Fatalf("receiver Connect: %v", err)
	}
	t.Cleanup(receiverRuntime.Close)
	senderAccepted := <-accepted
	if senderAccepted.err != nil {
		t.Fatalf("sender Accept: %v", senderAccepted.err)
	}
	senderRuntime := senderAccepted.runtime
	t.Cleanup(senderRuntime.Close)

	// Attach one production-wrapped WebRTC lane (sender: ownedPeerDataChannel -> Candidate -> lanewriter;
	// receiver: ownedPeerDataChannel -> Candidate -> HandedOffChannel -> lanewriter).
	signaling, err := v2peer.NewRuntimeReceiverSignaling(receiverRuntime)
	if err != nil {
		t.Fatal(err)
	}
	slots := &peerslot.Pool{}
	attempt, err := receiverPeerFactory.Start(ctx, signaling, receiverRuntime, integrationPeerSlot(t, slots))
	if err != nil {
		t.Fatalf("start receiver peer attempt: %v", err)
	}
	t.Cleanup(func() { _ = attempt.Close() })
	select {
	case <-attempt.Done():
	case <-time.After(v2PeerIntegrationTimeout):
		t.Fatal("timeout waiting for WebRTC lane admission")
	}
	if _, admitted := attempt.Lane(); !admitted {
		t.Fatalf("receiver peer attempt did not admit lane: outcome = %+v, err = %v", attempt.Outcome(), attempt.Err())
	}

	// Retire the initial relay lane so the production-wrapped WebRTC lane is the
	// sole carrier for both directions of the subsequent live control RPC.
	_ = initialSender.Close()
	_ = initialReceiver.Close()
	deadline := time.Now().Add(v2PeerIntegrationTimeout)
	for senderRuntime.AttachedLanes() != 1 {
		if time.Now().After(deadline) {
			t.Fatalf("sender attached lanes = %d, want 1", senderRuntime.AttachedLanes())
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Saturate the shared WebRTC SendCapacity bulk budget, then verify a live
	// bidirectional control RPC (ListChildren -> CatalogResult) succeeds through
	// the reserved aggregateControlReserve on both production-wrapped endpoints.
	saturator := newSendCapacitySaturator(t, loopback, sends)
	saturator.saturateBulkBudget(t)

	rpcCtx, rpcCancel := context.WithTimeout(ctx, 3*time.Second)
	defer rpcCancel()
	snapshot, err := receiverRuntime.Catalog().LoadDirectory(rpcCtx, receiverRuntime.Descriptor().SyntheticRoot())
	if err != nil {
		t.Fatalf("live control RPC stalled under saturated SendCapacity: %v", err)
	}
	if snapshot.EntryCount() != 1 {
		t.Fatalf("root catalog entries = %d, want 1", snapshot.EntryCount())
	}

	// Confirm bulk Send is still blocked after the RPC completed, proving the
	// control exchange used aggregateControlReserve rather than transient drain.
	postProbeCtx, postCancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer postCancel()
	if err := saturator.probe.Send(postProbeCtx, bytes.Repeat([]byte{0x33}, 64)); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("bulk Send after control RPC = %v, want context.DeadlineExceeded (buffered=%d)", err, saturator.totalBuffered())
	}
}
