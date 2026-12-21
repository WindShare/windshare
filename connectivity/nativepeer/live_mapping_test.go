package nativepeer

import (
	"context"
	"errors"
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

type failingGateway struct{ calls atomic.Int32 }

func (g *failingGateway) Create(context.Context, reachability.Request) (reachability.Lease, error) {
	g.calls.Add(1)
	return reachability.Lease{}, errors.New("port unreachable")
}
func (g *failingGateway) Renew(context.Context, reachability.Request, reachability.Lease) (reachability.Lease, error) {
	return reachability.Lease{}, errors.New("port unreachable")
}
func (g *failingGateway) Delete(context.Context, reachability.Request, reachability.Lease) error {
	return nil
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
	primaryEnded := make(chan struct{})
	pc.OnICECandidate(func(c *pion.ICECandidate) {
		if c == nil {
			close(primaryEnded)
		}
	})
	mapped := make(chan pion.ICECandidate, 4)
	pc.OnSupplementalCandidate(func(c *pion.ICECandidate) {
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
	select {
	case <-primaryEnded:
	case <-time.After(3 * time.Second):
		t.Fatal("OnICECandidate(nil) did not settle at gathering completion")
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
	select {
	case change := <-changes:
		if !change.LocalMappingReady {
			t.Fatal(change)
		}
	case <-time.After(time.Second):
		t.Fatal("mapping retry hint waited for the slower TCP lease")
	}
	close(gateway.releaseTCP)
	<-done
	if len(h.requests) != 1 || len(config.MappedEndpoints) != 0 || len(config.CurrentMappings()) != 2 {
		t.Fatal("mapping required a new attempt or rewrote the initial snapshot")
	}
	select {
	case change := <-changes:
		t.Fatal("duplicate mapping retry hint", change)
	default:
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

func TestMaintenanceAdvancesMultiGatewayFallbackWithoutTickerDelay(t *testing.T) {
	h := newHarness(t)
	defer h.native.Close(context.Background())
	pcp, natpmp, upnp := &failingGateway{}, &failingGateway{}, &mappedGateway{}
	var elapsed atomic.Int64
	h.native.config.Now = func() time.Time { return h.now.Add(time.Duration(elapsed.Load())) }
	h.native.config.Reachability = reachability.New(reachability.Config{
		Now:      h.native.config.Now,
		Gateways: []reachability.Gateway{pcp, natpmp, upnp},
	})
	h.native.config.Connect = pionpeer.NewPeerConnection
	req := request(1)
	changes, err := h.native.SetDemand(req.ProtocolSessionID, req.Binding.PeerPathID, true, false)
	if err != nil {
		t.Fatal(err)
	}
	pc, err := h.native.NewPeerConnection(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	// Register demand resource in authority before starting maintenance.
	h.native.Maintain(t.Context())
	elapsed.Store(int64(reachability.DefaultHeadStart))
	stopMaint := h.native.RetainMaintenance()
	defer stopMaint()
	start := time.Now()
	h.native.wakeMaintenance()
	select {
	case change := <-changes:
		if !change.LocalMappingReady {
			t.Fatalf("unexpected change: %+v", change)
		}
	case <-time.After(MaintenanceInterval / 2):
		t.Fatalf("multi-gateway fallback waited for MaintenanceInterval (elapsed=%v pcp=%d natpmp=%d)",
			time.Since(start), pcp.calls.Load(), natpmp.calls.Load())
	}
	if pcp.calls.Load() == 0 || natpmp.calls.Load() == 0 {
		t.Fatalf("expected PCP and NAT-PMP fallback before UPnP: pcp=%d natpmp=%d", pcp.calls.Load(), natpmp.calls.Load())
	}
}
