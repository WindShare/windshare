package nativepeer

import (
	"errors"
	"math"
	"testing"
	"time"

	"github.com/windshare/windshare/connectivity/pionpeer"
	"github.com/windshare/windshare/connectivity/reachability"
	"github.com/windshare/windshare/connectivity/reachability/gateway/upnp"
	"github.com/windshare/windshare/connectivity/throughput"
)

func TestDiagnosticCopiesProviderEvidence(t *testing.T) {
	at := time.Unix(12, 34)
	source := Observation{
		Subject:  Subject{ProtocolSessionID: [16]byte{1}, PeerPathID: [16]byte{2}, AttemptID: [16]byte{3}, Side: SideReceiver},
		Provider: &pionpeer.Event{At: at, Milestone: "provider_diagnostic", Diagnostic: &pionpeer.Diagnostic{Scope: "ice", Severity: "warning", Message: "unknown provider evidence"}},
	}
	record := source.DiagnosticRecord()
	source.Provider.Diagnostic.Message = "mutated"
	if !record.ObservedAt().Equal(at) || record.Payload().Get("diagnostic").Get("message").Text() != "unknown provider evidence" {
		t.Fatal("provider message borrowed")
	}
}
func TestDiagnosticDistinguishesUsefulWorkFromNetworkDemand(t *testing.T) {
	source := Observation{Parallelism: &ParallelismFacts{Decision: throughput.Decision{UsefulRate: 123, OutputRate: 456, RetryAfter: 30 * time.Second}, Demand: throughput.Observation{NetworkWaitingBytes: math.MaxUint64, InFlightBytes: 10, RemainingBytes: 30, RemainingKnown: true, CapacityWaitingBytes: 20}}}
	p := source.DiagnosticRecord().Payload().Get("parallelism")
	if p.Get("network_waiting_bytes").Uint() != math.MaxUint64 || p.Get("capacity_waiting_bytes").Uint() != 20 || p.Get("useful_rate").Uint() != 123 || p.Get("output_rate").Uint() != 456 || p.Get("retry_after_ms").Uint() != 30000 {
		t.Fatal("demand and measured delivery conflated")
	}
}

func TestDiagnosticPreservesSOAPFailureDuringCleanup(t *testing.T) {
	fault := &upnp.SOAPFault{Action: "GetSpecificPortMappingEntry", StatusCode: 500, Code: 714}
	event := reachability.Event{Kind: "lease-failed", Error: errors.Join(fault, reachability.ErrLeaseLost)}
	record := (Observation{Reachability: &event}).DiagnosticRecord()
	detail := record.Payload().Get("reachability")
	if detail.Get("soap_action").Text() != fault.Action || detail.Get("soap_code").Uint() != 714 || detail.Get("http_status").Uint() != 500 {
		t.Fatal("SOAP failure lost when combined with lease cleanup")
	}
}

func TestDiagnosticSeparatesRouterHoldFromRetry(t *testing.T) {
	event := reachability.Event{Kind: "lease-creation-unconfirmed", GatewayID: "192.168.1.1", CreationHold: reachability.DefaultLeaseTTL}
	detail := (Observation{Reachability: &event}).DiagnosticRecord().Payload().Get("reachability")
	if detail.Get("gateway_id").Text() != event.GatewayID || detail.Get("creation_hold_ms").Uint() != uint64(event.CreationHold.Milliseconds()) || detail.Get("retry_after_ms").Uint() != 0 {
		t.Fatal("a router exclusion must not advertise a scheduled retry", detail)
	}
}
