package nativepeer

import (
	"slices"
	"time"

	"github.com/windshare/windshare/connectivity/pionpeer"
	"github.com/windshare/windshare/connectivity/reachability"
	"github.com/windshare/windshare/connectivity/throughput"
	"github.com/windshare/windshare/core/observationstream"
)

const (
	DefaultObservationCapacity = 256
	SideSender                 = "sender"
	SideReceiver               = "receiver"
)

type Subject struct {
	ProtocolSessionID   [16]byte
	PeerPathID          [16]byte
	AttemptID           [16]byte
	AttemptSequence     uint64
	NetworkGenerationID uint64
	ICEProfileID        string
	Side                string
}

// An absent identity means unknown attribution. A path-owned gateway operation
// can outlive an attempt, so it never borrows the currently active attempt ID.
type Observation struct {
	Subject      Subject
	Provider     *pionpeer.Event
	Reachability *reachability.Event
	Lifecycle    *LifecycleFacts
	Admission    *AdmissionFacts
	Parallelism  *ParallelismFacts
}

type ParallelismFacts struct {
	At       time.Time
	Decision throughput.Decision
	Demand   throughput.Observation
}

func (n *NativePeerConnectivity) ObserveParallelism(subject Subject, decision throughput.Decision, demand throughput.Observation) {
	if n == nil {
		return
	}
	subject.Side = n.config.Side
	n.producer.TryPublish(Observation{Subject: subject, Parallelism: &ParallelismFacts{At: n.config.Now(), Decision: decision, Demand: demand}})
}

func (n *NativePeerConnectivity) ObserveContentRecovery(subject Subject, direct bool) {
	if n == nil {
		return
	}
	subject.Side = n.config.Side
	n.producer.TryPublish(Observation{Subject: subject,
		Lifecycle: &LifecycleFacts{Kind: ContentRecoveryRequested, At: n.config.Now(), Content: true, Direct: direct}})
}

type LifecycleKind string

const (
	DemandChanged            LifecycleKind = "demand_changed"
	NetworkChanged           LifecycleKind = "network_changed"
	PathClosed               LifecycleKind = "path_closed"
	ContentRecoveryRequested LifecycleKind = "content_recovery_requested"
)

type LifecycleFacts struct {
	Kind               LifecycleKind
	At                 time.Time
	Content            bool
	Direct             bool
	PreviousGeneration uint64
}

func (n *NativePeerConnectivity) observeLifecycleLocked(key pathKey, path *pathResources, kind LifecycleKind, previous uint64) {
	n.producer.TryPublish(Observation{Subject: Subject{ProtocolSessionID: key.session, PeerPathID: [16]byte(key.path), NetworkGenerationID: path.generation, Side: n.config.Side},
		Lifecycle: &LifecycleFacts{Kind: kind, At: n.config.Now(), Content: path.content, Direct: path.connected(), PreviousGeneration: previous}})
}

func (n *NativePeerConnectivity) Observations() <-chan Observation {
	if n == nil {
		return nil
	}
	return n.observations
}
func (n *NativePeerConnectivity) CompleteObservations() observationstream.Completion {
	if n == nil {
		return observationstream.Completion{}
	}
	return n.producer.Complete()
}

// TURNAttemptConfig binds only selected-pair evidence to the attempt. TURN
// uses no direct ICE profile or gateway lease and its provider logs can
// contain allocation details that don't belong in the observation stream.
func (n *NativePeerConnectivity) TURNAttemptConfig(request AttemptRequest) pionpeer.AttemptConfig {
	b := request.Binding
	config := pionpeer.AttemptConfig{ProtocolSessionID: request.ProtocolSessionID, PeerPathID: b.PeerPathID, AttemptID: b.AttemptID}
	if n.Observations() == nil {
		return config
	}
	subject := Subject{ProtocolSessionID: request.ProtocolSessionID, PeerPathID: b.PeerPathID, AttemptID: b.AttemptID,
		AttemptSequence: b.AttemptSequence, Side: n.config.Side}
	config.Observe = func(event pionpeer.Event) {
		if event.Pair != nil {
			n.observeProvider(subject, event)
		}
	}
	return config
}

func (n *NativePeerConnectivity) observeProvider(subject Subject, event pionpeer.Event) {
	if event.Diagnostic != nil {
		copy := *event.Diagnostic
		event.Diagnostic = &copy
	}
	if event.Candidate != nil {
		copy := *event.Candidate
		event.Candidate = &copy
	}
	if event.Pair != nil {
		copy := *event.Pair
		event.Pair = &copy
	}
	n.producer.TryPublish(Observation{Subject: subject, Provider: &event})
}

func (n *NativePeerConnectivity) observeReachability(event reachability.Event) {
	subject := Subject{NetworkGenerationID: event.Endpoint.Generation, Side: n.config.Side}
	n.mu.Lock()
	for key, path := range n.paths {
		if slices.Contains(n.pathEndpointsLocked(path), event.Endpoint) {
			subject.ProtocolSessionID = key.session
			subject.PeerPathID = [16]byte(key.path)
			break
		}
	}
	n.mu.Unlock()
	n.producer.TryPublish(Observation{Subject: subject, Reachability: &event})
}
