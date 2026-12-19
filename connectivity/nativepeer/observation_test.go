package nativepeer

import (
	"testing"
	"time"

	"github.com/windshare/windshare/connectivity/pionpeer"
	"github.com/windshare/windshare/connectivity/v2signal"
)

func TestTURNObservesOnlySelectedPairWithAttemptIdentity(t *testing.T) {
	n := newTestConnectivity(t, Config{ObservationCapacity: 4, Side: SideReceiver})
	req := request(3)
	req.Binding.Purpose = v2signal.TURNRelay
	cfg := n.TURNAttemptConfig(req)
	cfg.Observe(pionpeer.Event{Milestone: "provider_created", State: "turn"})
	cfg.Observe(pionpeer.Event{Milestone: "selected_pair", At: time.Now(), Pair: &pionpeer.PairFacts{
		LocalType: "relay", RemoteType: "relay", Protocol: "udp", RoundTripTime: 12 * time.Millisecond,
	}})
	select {
	case got := <-n.Observations():
		want := Subject{ProtocolSessionID: req.ProtocolSessionID, PeerPathID: req.Binding.PeerPathID,
			AttemptID: req.Binding.AttemptID, AttemptSequence: 3, Side: SideReceiver}
		if got.Subject != want || got.DiagnosticRecord().Payload().Get("selected_pair").Get("pair_rtt_ms").Uint() != 12 {
			t.Fatalf("unexpected TURN observation: %+v", got)
		}
	default:
		t.Fatal("missing TURN pair")
	}
}
