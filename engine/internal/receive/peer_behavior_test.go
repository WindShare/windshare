package receive

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	pion "github.com/pion/webrtc/v4"

	"github.com/windshare/windshare/connectivity/nativepeer"
	"github.com/windshare/windshare/connectivity/v2peer"
	"github.com/windshare/windshare/connectivity/v2peer/peerset"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/framechannel"
	"github.com/windshare/windshare/core/session"
	"github.com/windshare/windshare/core/session/protocolsession"
	receiversession "github.com/windshare/windshare/core/session/receiversession"
	"github.com/windshare/windshare/core/transfer"
	transferfault "github.com/windshare/windshare/core/transfer/fault"
	transferlanes "github.com/windshare/windshare/core/transfer/lanes"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/engine/internal/task"
)

func TestReceiverPeerDispositionOwnsSessionClosure(t *testing.T) {
	retained := errors.Join(context.Canceled, errors.New("peer shutdown failed"))
	for _, test := range []struct {
		name        string
		disposition receiverPeerDisposition
		signal      receiverPeerSignal
		closed      int32
		local       bool
		warning     bool
	}{
		{"path failure", receiverPeerFallbackAllowed, receiverPeerFailed, 0, false, false},
		{"session unavailable", receiverPeerSessionUnavailable, receiverPeerRuntimeTerminal, 0, false, false},
		{"session unsafe", receiverPeerSessionUnsafe, receiverPeerSessionFatal, 1, false, true},
		{"local stop with residue", receiverPeerLocalStop, 0, 0, true, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			observation, events := newTestObservation(t)
			attempt := newCLIReceiverPeerAttempt()
			runtime := &testRuntimeCloser{}
			attempt.finishOutcome(NewPeerOutcome(test.disposition, retained))
			var signals []receiverPeerSignal
			local := (&runner{}).monitorReceiverPeer(attempt, runtime, protocolsession.ProtocolSessionID{1}, observation, func(signal receiverPeerSignal) { signals = append(signals, signal) })
			if local != test.local || runtime.calls.Load() != test.closed {
				t.Fatalf("local=%v closes=%d", local, runtime.calls.Load())
			}
			if test.signal == 0 {
				if len(signals) != 0 {
					t.Fatal(signals)
				}
			} else if len(signals) != 1 || signals[0] != test.signal {
				t.Fatal(signals)
			}
			warnings := warningEvents(*events)
			if (len(warnings) > 0) != test.warning {
				t.Fatalf("warnings=%v", warnings)
			}
			if test.warning && !errors.Is(warnings[0].(Warning).Cause, retained) {
				t.Fatalf("joined failure=%v", warnings[0])
			}
		})
	}
}

type fakeTestPeerConnection struct {
	closeErr error
	local    *pion.SessionDescription
}

func (*fakeTestPeerConnection) OnICECandidate(func(*pion.ICECandidate))                {}
func (*fakeTestPeerConnection) OnConnectionStateChange(func(pion.PeerConnectionState)) {}
func (*fakeTestPeerConnection) OnDataChannel(func(*pion.DataChannel))                  {}
func (*fakeTestPeerConnection) CreateDataChannel(string, *pion.DataChannelInit) (*pion.DataChannel, error) {
	return &pion.DataChannel{}, nil
}
func (*fakeTestPeerConnection) CreateOffer(*pion.OfferOptions) (pion.SessionDescription, error) {
	return pion.SessionDescription{Type: pion.SDPTypeOffer, SDP: "v=0\r\ns=test\r\n"}, nil
}
func (p *fakeTestPeerConnection) SetLocalDescription(desc pion.SessionDescription) error {
	copyDesc := desc
	p.local = &copyDesc
	return nil
}
func (p *fakeTestPeerConnection) LocalDescription() *pion.SessionDescription       { return p.local }
func (*fakeTestPeerConnection) SetRemoteDescription(pion.SessionDescription) error { return nil }
func (*fakeTestPeerConnection) AddICECandidate(pion.ICECandidateInit) error        { return nil }
func (p *fakeTestPeerConnection) Close() error                                     { return p.closeErr }

type fakeTestPeerChannel struct {
	opened chan struct{}
	done   chan struct{}
}

func (*fakeTestPeerChannel) Send(context.Context, framechannel.Frame) error         { return nil }
func (*fakeTestPeerChannel) SendTerminal(context.Context, framechannel.Frame) error { return nil }
func (*fakeTestPeerChannel) Recv() <-chan framechannel.Frame                        { return nil }
func (*fakeTestPeerChannel) State() framechannel.ChannelState                       { return framechannel.Open }
func (*fakeTestPeerChannel) Close() error                                           { return nil }
func (c *fakeTestPeerChannel) Opened() <-chan struct{}                              { return c.opened }
func (c *fakeTestPeerChannel) Done() <-chan struct{}                                { return c.done }
func (*fakeTestPeerChannel) Err() error                                             { return nil }
func (*fakeTestPeerChannel) Fail(error)                                             {}

type fakeTestPeerLanes struct{}

func (fakeTestPeerLanes) RequestLane(ctx context.Context, _ uint32) (protocolsession.LaneGrant, error) {
	<-ctx.Done()
	return protocolsession.LaneGrant{}, ctx.Err()
}
func (fakeTestPeerLanes) AttachLane(ctx context.Context, _ protocolsession.LaneGrant, _ protocolsession.FrameChannel, _ transferlanes.Route) (receiversession.LaneAdmissionResult, error) {
	<-ctx.Done()
	return receiversession.LaneAdmissionResult{}, ctx.Err()
}
func (fakeTestPeerLanes) LaneSet() *transferlanes.Set          { return nil }
func (fakeTestPeerLanes) DetachLane(session.LaneIdentity) bool { return false }
func (fakeTestPeerLanes) UsableLaneDone(session.LaneIdentity) (<-chan struct{}, bool) {
	return nil, false
}

func stoppingRuntimePeerSetResult(t *testing.T, peerCloseErr error) peerset.Result {
	t.Helper()
	factory, err := v2peer.NewReceiverFactory(v2peer.ReceiverFactoryConfig{
		Native: &nativepeer.NativePeerConnectivity{},
		PeerConnections: v2peer.ReceiverPeerConnectionFactoryFunc(func(pion.Configuration) (v2peer.ReceiverPeerConnection, error) {
			return &fakeTestPeerConnection{closeErr: peerCloseErr}, nil
		}),
		DataChannels: v2peer.DataChannelAdapterFunc(func(*pion.DataChannel) (v2peer.PeerDataChannel, error) {
			return &fakeTestPeerChannel{opened: make(chan struct{}), done: make(chan struct{})}, nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	signaling, err := v2peer.NewRuntimeReceiverSignaling(&receiversession.Runtime{})
	if err != nil {
		t.Fatal(err)
	}
	receiverSession, err := peerset.OpenReceiverSession(t.Context(), peerset.Config{}, peerset.ReceiverConfig{
		Factory:   factory,
		Signaling: signaling,
		Lanes:     fakeTestPeerLanes{},
		Demand:    peerset.ContentDemand,
	})
	if err != nil {
		t.Fatal(err)
	}
	<-receiverSession.Done()
	return receiverSession.Result()
}

func TestPeerSetResultPreservesSessionUnavailableVsUnsafeMonitorBehavior(t *testing.T) {
	shutdownErr := errors.New("peer shutdown failed")
	sessionFault, err := transferfault.NewSession(transferfault.ScopeSessionTerminal, transferfault.SessionProtocol)
	if err != nil {
		t.Fatal(err)
	}
	boundaryRuntimeClosed := transferfault.Wrap(sessionFault, session.ErrRuntimeClosed)

	cleanUnavailable := stoppingRuntimePeerSetResult(t, nil)
	cleanMonitorOutcome := monitorOutcomeFromPeerSetResult(cleanUnavailable)
	if cleanMonitorOutcome.disposition != receiverPeerSessionUnavailable ||
		cleanMonitorOutcome.diagnosticsTruncated ||
		!errors.Is(cleanMonitorOutcome.retainedCause, session.ErrRuntimeClosed) {
		t.Fatalf("clean unavailable outcome = %+v, want SessionUnavailable preserving ErrRuntimeClosed", cleanMonitorOutcome)
	}

	secondaryUnavailable := stoppingRuntimePeerSetResult(t, shutdownErr)
	secondaryMonitorOutcome := monitorOutcomeFromPeerSetResult(secondaryUnavailable)
	if secondaryMonitorOutcome.disposition != receiverPeerSessionUnavailable ||
		!errors.Is(secondaryMonitorOutcome.retainedCause, shutdownErr) {
		t.Fatalf("secondary unavailable outcome = %+v, want SessionUnavailable retaining teardown error", secondaryMonitorOutcome)
	}

	for _, test := range []struct {
		name        string
		outcome     receiverPeerMonitorOutcome
		wantLocal   bool
		wantSignal  receiverPeerSignal
		wantCloses  int32
		wantWarning bool
		wantCode    FailureCode
		wantCause   error
	}{
		{
			name:        "runtime stopping emits no warning and does not close runtime",
			outcome:     cleanMonitorOutcome,
			wantSignal:  receiverPeerRuntimeTerminal,
			wantCloses:  0,
			wantWarning: false,
		},
		{
			name:        "runtime stopping with secondary teardown failure stays quiet to users without closing runtime",
			outcome:     secondaryMonitorOutcome,
			wantSignal:  receiverPeerRuntimeTerminal,
			wantCloses:  0,
			wantWarning: false,
		},
		{
			name: "session unsafe wrapping boundary error warns with peer protocol code and closes runtime",
			outcome: receiverPeerMonitorOutcome{
				disposition:   receiverPeerSessionUnsafe,
				retainedCause: boundaryRuntimeClosed,
			},
			wantSignal:  receiverPeerSessionFatal,
			wantCloses:  1,
			wantWarning: true,
			wantCode:    FailurePeerSessionProtocol,
			wantCause:   boundaryRuntimeClosed,
		},
		{
			name: "session unsafe with truncated diagnostics warns conservatively with FailureUnexpected",
			outcome: receiverPeerMonitorOutcome{
				disposition:          receiverPeerSessionUnsafe,
				retainedCause:        boundaryRuntimeClosed,
				diagnosticsTruncated: true,
			},
			wantSignal:  receiverPeerSessionFatal,
			wantCloses:  1,
			wantWarning: true,
			wantCode:    FailureUnexpected,
			wantCause:   boundaryRuntimeClosed,
		},
		{
			name: "session terminal without sealed outcome or cause fails closed to session unsafe with protocol warning",
			outcome: monitorOutcomeFromPeerSetResult(peerset.Result{
				Scope: protocolsession.PeerFailureSessionTerminal,
			}),
			wantSignal:  receiverPeerSessionFatal,
			wantCloses:  1,
			wantWarning: true,
			wantCode:    FailurePeerSessionProtocol,
		},
		{
			name: "session terminal without sealed outcome fails closed to session unsafe",
			outcome: monitorOutcomeFromPeerSetResult(peerset.Result{
				Scope: protocolsession.PeerFailureSessionTerminal,
				Cause: shutdownErr,
			}),
			wantSignal:  receiverPeerSessionFatal,
			wantCloses:  1,
			wantWarning: true,
			wantCode:    FailurePeerSessionProtocol,
			wantCause:   shutdownErr,
		},
		{
			name: "local stop stays silent",
			outcome: monitorOutcomeFromPeerSetResult(peerset.Result{
				Stopped: true,
				Cause:   session.ErrRuntimeClosed,
			}),
			wantLocal:   true,
			wantCloses:  0,
			wantWarning: false,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			observation, events := newTestObservation(t)
			attempt := newCLIReceiverPeerAttempt()
			runtime := &testRuntimeCloser{}
			attempt.finishOutcome(test.outcome)

			var signals []receiverPeerSignal
			local := (&runner{}).monitorReceiverPeer(
				attempt, runtime, protocolsession.ProtocolSessionID{1}, observation,
				func(signal receiverPeerSignal) { signals = append(signals, signal) },
			)
			if local != test.wantLocal || runtime.calls.Load() != test.wantCloses {
				t.Fatalf("local=%v closes=%d, want local=%v closes=%d", local, runtime.calls.Load(), test.wantLocal, test.wantCloses)
			}
			if test.wantSignal == 0 {
				if len(signals) != 0 {
					t.Fatalf("signals=%v, want none", signals)
				}
			} else if len(signals) != 1 || signals[0] != test.wantSignal {
				t.Fatalf("signals=%v, want [%v]", signals, test.wantSignal)
			}
			warnings := warningEvents(*events)
			if !test.wantWarning {
				if len(warnings) != 0 {
					t.Fatalf("warnings=%v, want none", warnings)
				}
				return
			}
			if len(warnings) != 1 {
				t.Fatalf("warnings=%v, want 1", warnings)
			}
			warning := warnings[0].(Warning)
			if test.wantCode != 0 && warning.Code != test.wantCode {
				t.Fatalf("warning.Code=%v, want %v", warning.Code, test.wantCode)
			}
			if test.wantCause != nil && !errors.Is(warning.Cause, test.wantCause) {
				t.Fatalf("warning.Cause=%v, want %v", warning.Cause, test.wantCause)
			}
		})
	}
}

func TestPeerTerminationEmitsDiagnosticRecordWithoutUserWarning(t *testing.T) {
	shutdownErr := errors.New("peer shutdown failed")
	factory, err := v2peer.NewReceiverFactory(v2peer.ReceiverFactoryConfig{
		Native: &nativepeer.NativePeerConnectivity{},
		PeerConnections: v2peer.ReceiverPeerConnectionFactoryFunc(func(pion.Configuration) (v2peer.ReceiverPeerConnection, error) {
			return &fakeTestPeerConnection{closeErr: shutdownErr}, nil
		}),
		DataChannels: v2peer.DataChannelAdapterFunc(func(*pion.DataChannel) (v2peer.PeerDataChannel, error) {
			return &fakeTestPeerChannel{opened: make(chan struct{}), done: make(chan struct{})}, nil
		}),
		ReceiverTerminationObservationCapacity: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	signaling, err := v2peer.NewRuntimeReceiverSignaling(&receiversession.Runtime{})
	if err != nil {
		t.Fatal(err)
	}
	receiverSession, err := peerset.OpenReceiverSession(t.Context(), peerset.Config{}, peerset.ReceiverConfig{
		Factory:   factory,
		Signaling: signaling,
		Lanes:     fakeTestPeerLanes{},
		Demand:    peerset.ContentDemand,
	})
	if err != nil {
		t.Fatal(err)
	}
	<-receiverSession.Done()
	trace := <-factory.ReceiverTerminationObservations()

	stream, err := diagnostics.NewStream(8, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	var emitted []task.Event
	observation := newObservation(task.Control{
		Emit: func(event task.Event) bool {
			emitted = append(emitted, event)
			return true
		},
		Diagnostics: stream.Sink(),
	}, true, nil)
	observation.session = protocolsession.ProtocolSessionID{7}
	observation.peerTerminated(trace, ReceiverLocalStopRuntimeSessionFailure)
	stream.Close()

	if len(emitted) != 0 {
		t.Fatalf("peerTerminated emitted user task events %#v, want none", emitted)
	}
	var records []diagnostics.Record
	for rec := range stream.Records() {
		records = append(records, rec)
	}
	if len(records) != 1 || records[0].Name() != "receiver_termination" {
		t.Fatalf("diagnostic records = %+v, want single receiver_termination record", records)
	}
	payload := records[0].Payload()
	if payload.Get("disposition").Text() != string(v2peer.ReceiverDispositionSessionUnavailable) ||
		!payload.Get("peer_shutdown_failed").Bool() ||
		payload.Get("local_stop_reason").Text() != "runtime_session_failure" {
		t.Fatalf("receiver_termination payload = %+v, want session_unavailable + peer_shutdown_failed=true", payload)
	}
}

type fakeTerminationObservationSource struct {
	terminations chan v2peer.ReceiverTerminationTrace
	diagnostics  chan v2peer.PeerDiagnosticObservation
	closeOnce    sync.Once
}

func (s *fakeTerminationObservationSource) ReceiverTerminationObservations() <-chan v2peer.ReceiverTerminationTrace {
	return s.terminations
}

func (s *fakeTerminationObservationSource) PeerDiagnostics() <-chan v2peer.PeerDiagnosticObservation {
	return s.diagnostics
}

func (s *fakeTerminationObservationSource) CompleteObservations() v2peer.ReceiverObservationCompletion {
	s.closeOnce.Do(func() {
		close(s.terminations)
		close(s.diagnostics)
	})
	return v2peer.ReceiverObservationCompletion{}
}

func TestLocalStopFlushesQueuedPeerTerminationsBeforeLatching(t *testing.T) {
	stream, err := diagnostics.NewStream(8, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	observation := newObservation(task.Control{
		Diagnostics: stream.Sink(),
	}, true, nil)
	observation.session = protocolsession.ProtocolSessionID{9}
	source := &fakeTerminationObservationSource{
		terminations: make(chan v2peer.ReceiverTerminationTrace, 4),
		diagnostics:  make(chan v2peer.PeerDiagnosticObservation),
	}
	stop := &receiverLocalStop{}
	observation.registerReceiverFactory(source, stop)

	// Buffer a termination that happened before local stop (for example the peer
	// failure that triggers p2p-only shutdown), then immediately latch localStop.
	source.terminations <- v2peer.ReceiverTerminationTrace{}
	stop.record(ReceiverLocalStopOutputAdmission)
	// Emit a subsequent termination caused after localStop latched.
	source.terminations <- v2peer.ReceiverTerminationTrace{}

	observation.complete()
	stream.Close()

	var reasons []string
	for rec := range stream.Records() {
		if rec.Name() == "receiver_termination" {
			reasons = append(reasons, rec.Payload().Get("local_stop_reason").Text())
		}
	}
	if len(reasons) != 2 || reasons[0] != "none" || reasons[1] != "output_admission" {
		t.Fatalf("local_stop_reason sequence = %v, want [none output_admission]", reasons)
	}
}
func TestReceiverPeerReadyDetachAndCloseJoin(t *testing.T) {
	observation, events := newTestObservation(t)
	attempt := newCLIReceiverPeerAttempt()
	attempt.lane = session.LaneIdentity{ID: 2, Epoch: 1}
	signals := make(chan receiverPeerSignal, 2)
	done := make(chan struct{})
	stop := &receiverLocalStop{}
	peer := &activeReceiverPeer{attempt: attempt, done: done, localStop: stop}
	go func() {
		defer close(done)
		(&runner{}).monitorReceiverPeer(attempt, &testRuntimeCloser{}, protocolsession.ProtocolSessionID{1}, observation, func(signal receiverPeerSignal) { signals <- signal })
	}()
	close(attempt.ready)
	if signal := <-signals; signal != receiverPeerReady {
		t.Fatal(signal)
	}
	attempt.finish(errors.New("direct path lost"))
	if signal := <-signals; signal != receiverPeerDetached {
		t.Fatal(signal)
	}
	peer.CloseWithReason(ReceiverLocalStopNormalCompletion)
	peer.Close()
	if stop.snapshot() != ReceiverLocalStopNormalCompletion {
		t.Fatal(stop.snapshot())
	}
	adopted := 0
	for _, event := range *events {
		if _, ok := event.(LaneAdopted); ok {
			adopted++
		}
	}
	if adopted != 1 {
		t.Fatalf("adopted=%d", adopted)
	}
}
func TestReceiverContentPathsDescribeUsefulDeliveryAndRealFallback(t *testing.T) {
	observation, events := newTestObservation(t)
	paths := newReceiverContentPaths(observation)
	now := time.Unix(100, 0)
	direct := transferlanes.ContentActivity{Route: transferlanes.RouteDirect, AdmittedLanes: 1, UsefulBytes: 10, LastUsefulAt: now}
	relay := transferlanes.ContentActivity{Route: transferlanes.RouteRelay, AdmittedLanes: 1, UsefulBytes: 10, LastUsefulAt: now}
	paths.observeContent([]transferlanes.ContentActivity{direct}, now)
	paths.observeContent([]transferlanes.ContentActivity{direct, relay}, now)
	// Direct dropping without any new relay bytes (e.g. staggered crash/teardown)
	// transitions ContentPathRelay without inventing a fallback until relay delivers.
	paths.observeContent([]transferlanes.ContentActivity{relay}, now)
	for _, event := range *events {
		if _, ok := event.(FallbackObserved); ok {
			t.Fatal("stale pre-loss relay bytes invented fallback before post-loss delivery")
		}
	}
	relay.UsefulBytes = 20
	paths.observeContent([]transferlanes.ContentActivity{relay}, now)
	var selected []ContentPath
	fallbacks := 0
	for _, event := range *events {
		switch value := event.(type) {
		case ContentPathObserved:
			selected = append(selected, value.Path)
		case FallbackObserved:
			fallbacks++
		}
	}
	if len(selected) != 3 || selected[0] != ContentPathDirect || selected[1] != ContentPathDirectAndRelay || selected[2] != ContentPathRelay || fallbacks != 1 {
		t.Fatalf("paths=%v fallback=%d", selected, fallbacks)
	}
	// Idle but admitted peers carry no useful traffic; that cannot prove fallback.
	observation, events = newTestObservation(t)
	paths = newReceiverContentPaths(observation)
	direct.UsefulBytes = 0
	direct.LastUsefulAt = time.Time{}
	paths.observeContent([]transferlanes.ContentActivity{direct, relay}, now)
	relay.UsefulBytes = 30
	paths.observeContent([]transferlanes.ContentActivity{relay}, now)
	for _, event := range *events {
		if _, ok := event.(FallbackObserved); ok {
			t.Fatal("idle peer invented fallback")
		}
	}
}

func TestReceiverContentPathsDoNotClaimRelayFallbackWhenEveryLaneIsRetired(t *testing.T) {
	observation, events := newTestObservation(t)
	paths := newReceiverContentPaths(observation)
	now := time.Unix(100, 0)
	direct := transferlanes.ContentActivity{Route: transferlanes.RouteDirect, AdmittedLanes: 1, UsefulBytes: 10, LastUsefulAt: now}
	relay := transferlanes.ContentActivity{Route: transferlanes.RouteRelay, AdmittedLanes: 1, UsefulBytes: 10, LastUsefulAt: now.Add(time.Second)}
	paths.observeContent([]transferlanes.ContentActivity{direct, relay}, now.Add(time.Second))

	countEvents := func() (fallbacks int, selected []ContentPath) {
		for _, event := range *events {
			switch value := event.(type) {
			case FallbackObserved:
				fallbacks++
			case ContentPathObserved:
				selected = append(selected, value.Path)
			}
		}
		return fallbacks, selected
	}

	// Retiring every lane leaves recent useful bytes in ContentActivity history.
	// Neither a fallback nor a stale ContentPathRelay transition may fire, even
	// after direct's timestamp ages past the activity window while relay's is still recent.
	direct.AdmittedLanes, relay.AdmittedLanes = 0, 0
	paths.observeContent([]transferlanes.ContentActivity{direct, relay}, now.Add(receiverContentActivityWindow+500*time.Millisecond))
	if fallbacks, selected := countEvents(); fallbacks != 0 || len(selected) != 1 || selected[0] != ContentPathDirectAndRelay {
		t.Fatalf("after all lanes retired: fallbacks=%d paths=%v, want 0 and [DirectAndRelay]", fallbacks, selected)
	}

	// An idle admitted TURN lane cannot combine with a retired relay route's
	// historical bytes to synthesize a fallback.
	idleTURN := transferlanes.ContentActivity{Route: transferlanes.RouteTURN, AdmittedLanes: 1}
	paths.observeContent([]transferlanes.ContentActivity{direct, relay, idleTURN}, now.Add(receiverContentActivityWindow+500*time.Millisecond))
	if fallbacks, _ := countEvents(); fallbacks != 0 {
		t.Fatalf("after idle TURN with retired relay: fallbacks=%d, want 0", fallbacks)
	}

	// Re-admitting relay without delivering new bytes still cannot fire a fallback.
	relay.AdmittedLanes = 1
	relay.LastUsefulAt = time.Time{}
	paths.observeContent([]transferlanes.ContentActivity{direct, relay}, now.Add(receiverContentActivityWindow+time.Second))
	if fallbacks, _ := countEvents(); fallbacks != 0 {
		t.Fatalf("after idle relay re-admitted: fallbacks=%d, want 0", fallbacks)
	}

	// Once an admitted relay lane delivers new content while direct remains
	// absent, the fallback and ContentPathRelay transition are reported immediately.
	relay.UsefulBytes = 20
	relay.LastUsefulAt = now.Add(receiverContentActivityWindow + time.Second)
	paths.observeContent([]transferlanes.ContentActivity{direct, relay}, relay.LastUsefulAt)
	if fallbacks, selected := countEvents(); fallbacks != 1 || len(selected) != 2 || selected[1] != ContentPathRelay {
		t.Fatalf("after relay resumed: fallbacks=%d paths=%v, want 1 and [DirectAndRelay Relay]", fallbacks, selected)
	}
}

func TestReceiverContentPathsDisarmFallbackWhenDirectRecovers(t *testing.T) {
	now := time.Unix(100, 0)
	t.Run("every route drops then both recover", func(t *testing.T) {
		observation, events := newTestObservation(t)
		paths := newReceiverContentPaths(observation)
		direct := transferlanes.ContentActivity{Route: transferlanes.RouteDirect, AdmittedLanes: 1, UsefulBytes: 10, LastUsefulAt: now}
		relay := transferlanes.ContentActivity{Route: transferlanes.RouteRelay, AdmittedLanes: 1, UsefulBytes: 10, LastUsefulAt: now}
		paths.observeContent([]transferlanes.ContentActivity{direct, relay}, now)

		direct.AdmittedLanes, relay.AdmittedLanes = 0, 0
		paths.observeContent([]transferlanes.ContentActivity{direct, relay}, now)

		direct.AdmittedLanes, relay.AdmittedLanes = 1, 1
		direct.UsefulBytes, relay.UsefulBytes = 20, 20
		direct.LastUsefulAt, relay.LastUsefulAt = now.Add(time.Second), now.Add(time.Second)
		paths.observeContent([]transferlanes.ContentActivity{direct, relay}, now.Add(time.Second))

		for _, event := range *events {
			if _, ok := event.(FallbackObserved); ok {
				t.Fatal("reported WebRTC unavailable after direct recovered")
			}
		}
	})

	t.Run("direct drops before relay carries traffic then direct recovers", func(t *testing.T) {
		observation, events := newTestObservation(t)
		paths := newReceiverContentPaths(observation)
		direct := transferlanes.ContentActivity{Route: transferlanes.RouteDirect, AdmittedLanes: 1, UsefulBytes: 10, LastUsefulAt: now}
		relay := transferlanes.ContentActivity{Route: transferlanes.RouteRelay, AdmittedLanes: 1}
		paths.observeContent([]transferlanes.ContentActivity{direct, relay}, now)

		direct.AdmittedLanes = 0
		paths.observeContent([]transferlanes.ContentActivity{direct, relay}, now)

		direct.AdmittedLanes = 1
		paths.observeContent([]transferlanes.ContentActivity{direct, relay}, now)

		relay.UsefulBytes, relay.LastUsefulAt = 10, now.Add(time.Second)
		paths.observeContent([]transferlanes.ContentActivity{direct, relay}, now.Add(time.Second))

		for _, event := range *events {
			if _, ok := event.(FallbackObserved); ok {
				t.Fatal("stale fallbackPending fired during healthy parallel delivery")
			}
		}
	})
}

func TestReceiverContentPathsResetGenerationPreservesPublishedPathAndIdentity(t *testing.T) {
	now := time.Unix(100, 0)
	t.Run("replacement starting on relay does not inherit prior generation direct loss", func(t *testing.T) {
		observation, events := newTestObservation(t)
		paths := newReceiverContentPaths(observation)
		rawOp := make([]byte, receivecontract.StableIdentityBytes)
		rawOp[0] = 7
		opID, err := receivecontract.OperationIDFromBytes(rawOp)
		if err != nil {
			t.Fatal(err)
		}
		rawJob := make([]byte, receivecontract.StableIdentityBytes)
		rawJob[0] = 9
		jobID, err := transfer.TransferJobIDFromBytes(rawJob)
		if err != nil {
			t.Fatal(err)
		}
		paths.setTransfer(opID, jobID)

		// Generation 1 delivered over Direct + Relay.
		paths.observeContent([]transferlanes.ContentActivity{
			{Route: transferlanes.RouteDirect, AdmittedLanes: 1, UsefulBytes: 10, LastUsefulAt: now},
			{Route: transferlanes.RouteRelay, AdmittedLanes: 1, UsefulBytes: 10, LastUsefulAt: now},
		}, now)

		paths.resetGeneration()
		if gotOp, gotJob := paths.transferIdentity(); gotOp != opID || gotJob != jobID {
			t.Fatalf("transferIdentity after reset = (%v, %v), want (%v, %v)", gotOp, gotJob, opID, jobID)
		}

		// Generation 2 starts on relay while its fresh direct handshake is still pending.
		gen2Now := now.Add(time.Second)
		paths.observeContent([]transferlanes.ContentActivity{
			{Route: transferlanes.RouteRelay, AdmittedLanes: 1, UsefulBytes: 10, LastUsefulAt: gen2Now},
		}, gen2Now)
		for _, event := range *events {
			if _, ok := event.(FallbackObserved); ok {
				t.Fatal("generation 2 startup on relay inherited generation 1 direct state as fallback")
			}
		}

		// Once generation 2 establishes direct traffic and later loses direct, fallback reports normally.
		gen2Direct := transferlanes.ContentActivity{Route: transferlanes.RouteDirect, AdmittedLanes: 1, UsefulBytes: 10, LastUsefulAt: gen2Now}
		gen2Relay := transferlanes.ContentActivity{Route: transferlanes.RouteRelay, AdmittedLanes: 1, UsefulBytes: 10, LastUsefulAt: gen2Now}
		paths.observeContent([]transferlanes.ContentActivity{gen2Direct, gen2Relay}, gen2Now)
		gen2Direct.AdmittedLanes = 0
		gen2Direct.LastUsefulAt = time.Time{}
		gen2Relay.UsefulBytes = 20
		gen2Relay.LastUsefulAt = gen2Now.Add(time.Second)
		paths.observeContent([]transferlanes.ContentActivity{gen2Direct, gen2Relay}, gen2Relay.LastUsefulAt)

		fallbacks := 0
		var selected []ContentPath
		for _, event := range *events {
			switch value := event.(type) {
			case FallbackObserved:
				fallbacks++
			case ContentPathObserved:
				selected = append(selected, value.Path)
			}
		}
		if fallbacks != 1 {
			t.Fatalf("fallbacks = %d, want 1", fallbacks)
		}
		if len(selected) != 4 || selected[0] != ContentPathDirectAndRelay || selected[1] != ContentPathRelay || selected[2] != ContentPathDirectAndRelay || selected[3] != ContentPathRelay {
			t.Fatalf("paths = %v, want [DirectAndRelay Relay DirectAndRelay Relay]", selected)
		}
	})

	t.Run("unchanged relay path across generations does not emit duplicate status", func(t *testing.T) {
		observation, events := newTestObservation(t)
		paths := newReceiverContentPaths(observation)
		paths.observeContent([]transferlanes.ContentActivity{
			{Route: transferlanes.RouteRelay, AdmittedLanes: 1, UsefulBytes: 10, LastUsefulAt: now},
		}, now)
		paths.resetGeneration()
		paths.observeContent([]transferlanes.ContentActivity{
			{Route: transferlanes.RouteRelay, AdmittedLanes: 1, UsefulBytes: 10, LastUsefulAt: now.Add(time.Second)},
		}, now.Add(time.Second))
		var selected []ContentPath
		for _, event := range *events {
			if value, ok := event.(ContentPathObserved); ok {
				selected = append(selected, value.Path)
			}
		}
		if len(selected) != 1 || selected[0] != ContentPathRelay {
			t.Fatalf("paths = %v, want single [Relay]", selected)
		}
	})
}

func TestReceiverPeerFactoryFailurePreservesRequiredAdmission(t *testing.T) {
	observation, events := newTestObservation(t)
	worker := &runner{receiverPeerFactory: func() (receiverPeerStarter, error) { return nil, errors.New("configuration failed") }}
	var signals []receiverPeerSignal
	peer := worker.startReceiverPeer(context.Background(), nil, observation, func(signal receiverPeerSignal) { signals = append(signals, signal) }, &receiverLocalStop{}, receiverPeerRequired)
	if peer != nil || len(signals) != 1 || signals[0] != receiverPeerFailed {
		t.Fatalf("peer=%v signals=%v", peer, signals)
	}
	if warnings := warningEvents(*events); len(warnings) != 1 || warnings[0].(Warning).Code != FailurePeerConfiguration {
		t.Fatalf("warnings=%v", warnings)
	}
}

type capturingPeerStarter struct {
	started func(context.Context) (receiverPeerAttempt, error)
}

func (s capturingPeerStarter) Start(ctx context.Context, _ *receiversession.Runtime) (receiverPeerAttempt, error) {
	return s.started(ctx)
}

func TestStartReceiverPeerIsolatesTaskCancelCause(t *testing.T) {
	t.Run("pre-canceled task cause becomes standard context.Canceled", func(t *testing.T) {
		observation, _ := newTestObservation(t)
		parent, cancel := context.WithCancelCause(context.Background())
		cancel(task.ErrCancelled)

		var observedCtx context.Context
		attempt := newCLIReceiverPeerAttempt()
		worker := &runner{receiverPeerFactory: func() (receiverPeerStarter, error) {
			return capturingPeerStarter{started: func(ctx context.Context) (receiverPeerAttempt, error) {
				observedCtx = ctx
				return attempt, nil
			}}, nil
		}}
		peer := worker.startReceiverPeer(parent, nil, observation, nil, &receiverLocalStop{}, receiverPeerPreferred)
		if peer == nil {
			t.Fatal("expected active peer")
		}
		defer peer.Close()

		if observedCtx == nil || observedCtx.Err() != context.Canceled {
			t.Fatalf("peer ctx err = %v, want context.Canceled", observedCtx.Err())
		}
		if cause := context.Cause(observedCtx); cause != context.Canceled {
			t.Fatalf("peer ctx cause = %v, want standard context.Canceled (leaked task cause)", cause)
		}
	})

	t.Run("mid-run task cancellation forwards standard context.Canceled", func(t *testing.T) {
		observation, _ := newTestObservation(t)
		parent, cancel := context.WithCancelCause(context.Background())
		defer cancel(nil)

		var observedCtx context.Context
		attempt := newCLIReceiverPeerAttempt()
		worker := &runner{receiverPeerFactory: func() (receiverPeerStarter, error) {
			return capturingPeerStarter{started: func(ctx context.Context) (receiverPeerAttempt, error) {
				observedCtx = ctx
				return attempt, nil
			}}, nil
		}}
		peer := worker.startReceiverPeer(parent, nil, observation, nil, &receiverLocalStop{}, receiverPeerPreferred)
		if peer == nil {
			t.Fatal("expected active peer")
		}
		defer peer.Close()

		if observedCtx.Err() != nil {
			t.Fatalf("live peer ctx already ended: %v", observedCtx.Err())
		}
		cancel(task.ErrCancelled)
		<-observedCtx.Done()
		if observedCtx.Err() != context.Canceled || context.Cause(observedCtx) != context.Canceled {
			t.Fatalf("peer ctx err=%v cause=%v, want context.Canceled", observedCtx.Err(), context.Cause(observedCtx))
		}
	})

	t.Run("mid-run parent deadline preserves DeadlineExceeded without leaking custom cause", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			observation, _ := newTestObservation(t)
			type ctxKey struct{}
			customDeadlineCause := errors.New("parent timeout cause")
			parent, cancel := context.WithTimeoutCause(
				context.WithValue(context.Background(), ctxKey{}, "peer-trace"),
				50*time.Millisecond,
				customDeadlineCause,
			)
			defer cancel()

			var observedCtx context.Context
			var attemptCtx context.Context
			var cancelAttempt context.CancelCauseFunc
			attempt := newCLIReceiverPeerAttempt()
			worker := &runner{receiverPeerFactory: func() (receiverPeerStarter, error) {
				return capturingPeerStarter{started: func(ctx context.Context) (receiverPeerAttempt, error) {
					observedCtx = ctx
					attemptCtx, cancelAttempt = context.WithCancelCause(ctx)
					return attempt, nil
				}}, nil
			}}
			peer := worker.startReceiverPeer(parent, nil, observation, nil, &receiverLocalStop{}, receiverPeerPreferred)
			if peer == nil {
				t.Fatal("expected active peer")
			}
			defer peer.Close()
			defer cancelAttempt(nil)

			if got := observedCtx.Value(ctxKey{}); got != "peer-trace" {
				t.Fatalf("peer ctx value = %v, want peer-trace", got)
			}
			<-observedCtx.Done()
			<-attemptCtx.Done()
			if observedCtx.Err() != context.DeadlineExceeded || context.Cause(observedCtx) != context.DeadlineExceeded {
				t.Fatalf("peer ctx err=%v cause=%v, want context.DeadlineExceeded", observedCtx.Err(), context.Cause(observedCtx))
			}
			if attemptCtx.Err() != context.DeadlineExceeded || context.Cause(attemptCtx) != context.DeadlineExceeded {
				t.Fatalf("derived attempt ctx err=%v cause=%v, want context.DeadlineExceeded", attemptCtx.Err(), context.Cause(attemptCtx))
			}
		})
	})

	t.Run("child WithCancelCause preserves its own local cause", func(t *testing.T) {
		parent, cancelParent := context.WithCancelCause(context.Background())
		defer cancelParent(nil)
		peerCtx := standardCancellationContext(parent)
		child, cancelChild := context.WithCancelCause(peerCtx)
		localErr := errors.New("peer negotiation timeout")
		cancelChild(localErr)
		if child.Err() != context.Canceled || context.Cause(child) != localErr {
			t.Fatalf("child ctx err=%v cause=%v, want local cause %v", child.Err(), context.Cause(child), localErr)
		}
	})
}
