package v2peer

import (
	"context"
	"errors"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/pion/ice/v4"
	pion "github.com/pion/webrtc/v4"

	"github.com/windshare/windshare/connectivity/v2signal"
	"github.com/windshare/windshare/core/session/protocolsession"

	"github.com/windshare/windshare/core/session"
	receiversession "github.com/windshare/windshare/core/session/receiversession"
)

var errReceiverLaneInstallation = errors.New("receiver lane installation failed after authenticated acceptance")

type acceptedInstallationFailureGate struct {
	accepted    chan struct{}
	contextDone chan struct{}
	release     chan struct{}
}

func newAcceptedInstallationFailureGate() *acceptedInstallationFailureGate {
	return &acceptedInstallationFailureGate{
		accepted: make(chan struct{}), contextDone: make(chan struct{}),
		release: make(chan struct{}),
	}
}

func (gate *acceptedInstallationFailureGate) attach(
	ctx context.Context,
	grant protocolsession.LaneGrant,
	channel protocolsession.FrameChannel,
) (receiversession.LaneAdmissionResult, error) {
	close(gate.accepted)
	<-ctx.Done()
	close(gate.contextDone)
	<-gate.release
	_ = channel.Close()
	return receiversession.LaneAdmissionResult{
		GrantOperationID: grant.OperationID,
		Lane: session.LaneIdentity{
			ID: grant.LaneID, Epoch: grant.LaneEpoch,
		},
		Disposition:      receiversession.LaneAdmissionAccepted,
		LaneInstallation: receiversession.LaneInstallationFailed,
	}, errReceiverLaneInstallation
}

func TestReceiverAcceptedInstallationFailureWinsAdmissionTimeout(t *testing.T) {
	timers := newRecordingReceiverPhaseTimerSource()
	gate := newAcceptedInstallationFailureGate()
	harness := newReceiverHarness(t, func(config *ReceiverFactoryConfig, _ *receiverTestSignaling) {
		config.PhaseTimers = timers
	})
	harness.lanes.attach = gate.attach
	receiveTest(t, timers.created)
	harness.answer(t)
	harness.channel.open()
	receiveTest(t, harness.lanes.requested)
	admission := receiveTest(t, timers.created)
	receiveTest(t, gate.accepted)
	admission.timer.Fire()
	receiveTest(t, gate.contextDone)
	assertReceiverAdmissionStillJoining(t, harness.attempt.Done())
	close(gate.release)
	receiveTest(t, harness.attempt.Done())
	assertAcceptedInstallationFailureOutcome(t, harness)
}

func TestReceiverAcceptedInstallationFailureWinsLifecycleCancellation(t *testing.T) {
	gate := newAcceptedInstallationFailureGate()
	harness := newReceiverHarness(t, nil)
	harness.lanes.attach = gate.attach
	harness.answer(t)
	harness.channel.open()
	receiveTest(t, harness.lanes.requested)
	receiveTest(t, gate.accepted)
	closed := make(chan error, 1)
	go func() { closed <- harness.attempt.Close() }()
	receiveTest(t, gate.contextDone)
	assertReceiverAdmissionStillJoining(t, harness.attempt.Done())
	close(gate.release)
	if err := receiveTest(t, closed); !errors.Is(err, errReceiverLaneInstallation) ||
		errors.Is(err, context.Canceled) {
		t.Fatalf("lifecycle cancellation replaced installation failure: %v", err)
	}
	assertAcceptedInstallationFailureOutcome(t, harness)
}

func TestReceiverAttachmentSettlementCannotMintAuthorityFromInconsistentResult(t *testing.T) {
	grant := protocolsession.LaneGrant{
		LaneID: 7, LaneEpoch: 3, OperationID: testOperationID(90),
	}
	accepted := receiversession.LaneAdmissionResult{
		GrantOperationID: grant.OperationID,
		Lane:             session.LaneIdentity{ID: grant.LaneID, Epoch: grant.LaneEpoch},
		Disposition:      receiversession.LaneAdmissionAccepted,
		LaneInstallation: receiversession.LaneInstallationFailed,
	}
	for name, admission := range map[string]receiversession.LaneAdmissionResult{
		"wrong grant operation": func() receiversession.LaneAdmissionResult {
			value := accepted
			value.GrantOperationID = testOperationID(91)
			return value
		}(),
		"accepted with rejection": func() receiversession.LaneAdmissionResult {
			value := accepted
			value.Rejection = protocolsession.LaneRejection{Code: protocolsession.LaneRejectStopping}
			return value
		}(),
		"claims installed with error": func() receiversession.LaneAdmissionResult {
			value := accepted
			value.LaneInstallation = receiversession.LaneInstalled
			return value
		}(),
	} {
		t.Run(name, func(t *testing.T) {
			settlement, err := receiverAttachmentSettlement(
				grant, admission, errReceiverLaneInstallation,
			)
			if settlement != receiverAdmissionUnverified || !errors.Is(err, ErrProtocol) {
				t.Fatalf("inconsistent settlement = %v, %v", settlement, err)
			}
		})
	}
}

func assertReceiverAdmissionStillJoining(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
		t.Fatal("receiver completed before authenticated installation settlement joined")
	default:
	}
}

func assertAcceptedInstallationFailureOutcome(t *testing.T, harness *receiverHarness) {
	t.Helper()
	outcome := harness.attempt.Outcome()
	if !errors.Is(outcome.RetainedCause(), errReceiverLaneInstallation) ||
		!errors.Is(outcome.RetainedCause(), errChannelAdmission) ||
		errors.Is(outcome.RetainedCause(), ErrPeerAdmissionTimeout) ||
		errors.Is(outcome.RetainedCause(), context.Canceled) ||
		outcome.TransitionAuthority() != ReceiverTerminalLocal ||
		outcome.TransitionProvenance() != ReceiverProvenanceLocalOperationContract ||
		outcome.LocallyCanceled() ||
		!outcome.HasRetainedCauseClass(ReceiverCauseChannelAdmission) {
		t.Fatalf("accepted installation outcome = %+v", outcome)
	}
	if _, admitted := harness.attempt.Lane(); admitted {
		t.Fatal("failed installation published an admitted lane")
	}
	if harness.peer.closeCalls.Load() != 1 || harness.channel.closeCalls.Load() != 1 {
		t.Fatalf(
			"failed installation teardown peer=%d channel=%d",
			harness.peer.closeCalls.Load(),
			harness.channel.closeCalls.Load(),
		)
	}
	_ = harness.attempt.Close()
	if harness.peer.closeCalls.Load() != 1 || harness.channel.closeCalls.Load() != 1 {
		t.Fatal("idempotent Close repeated authenticated installation teardown")
	}
}

func TestSelectedPeerRouteSafeDuringRemoteDescriptionStart(t *testing.T) {
	var settings pion.SettingEngine
	settings.SetICEMulticastDNSMode(ice.MulticastDNSModeDisabled)
	api := pion.NewAPI(pion.WithSettingEngine(settings))
	offerer, err := api.NewPeerConnection(pion.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	defer offerer.Close()
	if _, err := offerer.CreateDataChannel("route-race", nil); err != nil {
		t.Fatal(err)
	}
	offer, err := offerer.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}

	for range 4 {
		peer, err := api.NewPeerConnection(pion.Configuration{})
		if err != nil {
			t.Fatal(err)
		}
		stop := make(chan struct{})
		var readers sync.WaitGroup
		readers.Add(1)
		go func() {
			defer readers.Done()
			for {
				select {
				case <-stop:
					return
				default:
					if _, routeErr := selectedPeerRoute(peer, v2signal.InitialConnectivity); !errors.Is(routeErr, ErrNegotiation) {
						t.Errorf("unselected peer route err = %v, want ErrNegotiation", routeErr)
						return
					}
					runtime.Gosched()
				}
			}
		}()
		if err := peer.SetRemoteDescription(offer); err != nil {
			close(stop)
			readers.Wait()
			_ = peer.Close()
			t.Fatal(err)
		}
		deadline := time.Now().Add(time.Second)
		for peer.SCTP().Transport().ICETransport().Role() == pion.ICERoleUnknown && time.Now().Before(deadline) {
			runtime.Gosched()
		}
		close(stop)
		readers.Wait()
		_ = peer.Close()
		if _, routeErr := selectedPeerRoute(peer, v2signal.InitialConnectivity); !errors.Is(routeErr, ErrNegotiation) {
			t.Fatalf("closed peer route err = %v, want ErrNegotiation", routeErr)
		}
	}
}
