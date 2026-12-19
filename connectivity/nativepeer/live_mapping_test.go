package nativepeer

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	pion "github.com/pion/webrtc/v4"
	"github.com/windshare/windshare/connectivity/pionpeer"
	"github.com/windshare/windshare/connectivity/reachability"
)

type staggeredGateway struct {
	mappedGateway
	releaseTCP chan struct{}
}

func (g *staggeredGateway) Create(ctx context.Context, req reachability.Request) (reachability.Lease, error) {
	if req.Endpoint.Protocol == reachability.TCP {
		select {
		case <-ctx.Done():
			return reachability.Lease{}, ctx.Err()
		case <-g.releaseTCP:
		}
	}
	return g.mappedGateway.Create(ctx, req)
}

func TestContentAfterBrowseTricklesBeforeSiblingLeaseCompletes(t *testing.T) {
	h := newHarness(t)
	defer h.native.Close(context.Background())
	gateway := &staggeredGateway{releaseTCP: make(chan struct{})}
	var elapsed atomic.Int64
	h.native.config.Now = func() time.Time { return h.now.Add(time.Duration(elapsed.Load())) }
	h.native.config.Reachability = reachability.New(reachability.Config{
		Now: h.native.config.Now, Gateways: []reachability.Gateway{gateway},
	})
	gathered := make(chan struct{})
	h.native.config.Connect = func(base pion.Configuration, config pionpeer.AttemptConfig) (*pionpeer.Connection, error) {
		h.requests = append(h.requests, config)
		observe := config.Observe
		config.Observe = func(e pionpeer.Event) {
			observe(e)
			if e.Milestone == pionpeer.GatheringComplete {
				close(gathered)
			}
		}
		return pionpeer.NewPeerConnection(base, config)
	}
	req := request(1)
	setDemand := func(content bool) <-chan Change {
		changes, err := h.native.SetDemand(req.ProtocolSessionID, req.Binding.PeerPathID, content, false)
		if err != nil {
			t.Fatal(err)
		}
		return changes
	}
	changes := setDemand(false)
	pc, err := h.native.NewPeerConnection(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	mapped := make(chan pion.ICECandidate, 4)
	pc.OnICECandidate(func(c *pion.ICECandidate) {
		if c != nil && pc.IsMappedCandidate(c.ToJSON().Candidate) {
			mapped <- *c
		}
	})
	if _, err = pc.CreateDataChannel("test", nil); err != nil {
		t.Fatal(err)
	}
	offer, err := pc.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = pc.SetLocalDescription(offer); err != nil {
		t.Fatal(err)
	}
	select {
	case <-gathered:
	case <-time.After(3 * time.Second):
		t.Fatal("initial gathering timed out")
	}
	config := h.requests[0]
	if len(config.CurrentMappings()) > 0 {
		t.Fatal("browse generated a mapping")
	}
	setDemand(true)
	h.native.Maintain(t.Context())
	elapsed.Store(int64(reachability.DefaultHeadStart))
	done := make(chan struct{})
	go func() { defer close(done); h.native.Maintain(t.Context()) }()
	defer func() {
		select {
		case <-gateway.releaseTCP:
		default:
			close(gateway.releaseTCP)
		}
		<-done
	}()
	select {
	case got := <-mapped:
		if got.Protocol != pion.ICEProtocolUDP || got.Port != 4242 || got.RelatedPort != config.SocketLease.Endpoints()[0].Port() {
			t.Fatalf("wrong mapped candidate: %+v", got)
		}
	case <-done:
		t.Fatal("slow TCP returned before UDP was advertised")
	case <-time.After(3 * time.Second):
		t.Fatal("UDP mapping never reached active attempt")
	}
	close(gateway.releaseTCP)
	<-done
	if len(h.requests) != 1 || len(config.MappedEndpoints) != 0 || len(config.CurrentMappings()) != 2 {
		t.Fatal("mapping required a new attempt or rewrote the initial snapshot")
	}
	select {
	case change := <-changes:
		if !change.MappingReady {
			t.Fatal(change)
		}
	default:
		t.Fatal("mapping did not preserve retry hint")
	}
	setDemand(false)
	if len(config.CurrentMappings()) != 0 {
		t.Fatal("withdrawn mapping still publishable")
	}
	setDemand(true)
	if len(config.CurrentMappings()) != 2 {
		t.Fatal("live socket lease was lost")
	}
	if err := pc.Close(); err != nil {
		t.Fatal(err)
	}
	if len(config.CurrentMappings()) != 0 {
		t.Fatal("closed attempt still authorizes mappings")
	}
}
