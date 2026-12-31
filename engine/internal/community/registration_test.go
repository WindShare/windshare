package community

import (
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/windshare/windshare/connectivity/publicdial"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/serviceauthority"
	"github.com/windshare/windshare/engine/relayprofile"
)

type roamingPeerClient struct {
	*publicdial.CommunityClient
	delegated atomic.Bool
}

func (c *roamingPeerClient) DoObserved(req *http.Request) (*http.Response, publicdial.Peer, error) {
	resp, peer, err := c.CommunityClient.DoObserved(req)
	if c.delegated.Load() {
		peer = publicdial.Peer{Route: publicdial.BenchmarkDNS}
	}
	return resp, peer, err
}

func prepareSource(t *testing.T, p *Pool, scope *Scope, node *fakeCommunityNode) relayprofile.ReserveSource {
	t.Helper()
	reserve, err := p.Registration(t.Context(), scope.Origin, node.identity, func() uint64 { return scope.Generation })
	if err != nil {
		t.Fatal(err)
	}
	return reserve
}

func holdSource(t *testing.T, reserve relayprofile.ReserveSource) func() {
	t.Helper()
	slot := reserve()
	if slot.Release == nil {
		t.Fatalf("expected immediate admission: %+v", slot)
	}
	return slot.Release
}

func TestRegistrationRebindsFromPublicIPToDelegatedSite(t *testing.T) {
	now := time.Now()
	scope := Scope{Origin: "https://share.example", Generation: 1}
	a := newFakeCommunityNode(t, "a.example.org", 1, scope.Origin, now, true)
	b := newFakeCommunityNode(t, "b.example.org", 2, scope.Origin, now, true)
	c := newFakeCommunityNode(t, "c.example.org", 3, scope.Origin, now, true)
	client := &roamingPeerClient{CommunityClient: insecureLocalPolicy(a.server).CommunityClient()}
	p := New("", client, func() time.Time { return now }, diagnostics.Sink{})
	defer p.Close()
	for _, node := range []*fakeCommunityNode{a, b, c} {
		if !p.accept(node.gossip, "seed") {
			t.Fatal(node.identity)
		}
	}
	first, sibling := prepareSource(t, p, &scope, a), prepareSource(t, p, &scope, a)
	old := holdSource(t, first)
	holdSource(t, sibling)()
	client.delegated.Store(true)
	scope.Generation++
	releaseB := holdSource(t, prepareSource(t, p, &scope, b))
	defer holdSource(t, prepareSource(t, p, &scope, c))()

	// Saturate the existing verification lane so both recoveries join the
	// same check before it can complete. Neither can use the old IP meanwhile.
	for range cap(p.verifyProbes) {
		p.verifyProbes <- struct{}{}
	}
	wait := sibling()
	old()
	other := first()
	if wait.CheckDone == nil || wait.CheckDone != other.CheckDone || wait.Release != nil || other.Release != nil || a.probes.Load() != 1 {
		t.Fatal("recovery skipped the shared foreground probe budget")
	}
	for range cap(p.verifyProbes) {
		<-p.verifyProbes
	}
	<-wait.CheckDone
	blocked := first()
	if blocked.Release != nil || blocked.Changed == nil || blocked.Failure != nil {
		t.Fatal("previous public IP bypassed the current site limit")
	}
	releaseB()
	select {
	case <-blocked.Changed:
	default:
		t.Fatal("capacity release did not wake the old route")
	}
	defer holdSource(t, first)()
	defer holdSource(t, sibling)()
	if a.probes.Load() != 2 {
		t.Fatalf("expected one probe per egress, got %d", a.probes.Load())
	}
}

func TestPublishedBindingSurvivesEvictionAndIgnoresSupersededProbe(t *testing.T) {
	now := time.Now()
	scope := Scope{Origin: "https://share.example", Generation: 1}
	node := newFakeCommunityNode(t, "a.example.org", 1, scope.Origin, now, true)
	p := New("", insecureLocalPolicy(node.server).CommunityClient(), func() time.Time { return now }, diagnostics.Sink{})
	defer p.Close()
	if !p.accept(node.gossip, "seed") {
		t.Fatal("seed rejected")
	}
	reserve := prepareSource(t, p, &scope, node)
	holdSource(t, reserve)()
	delete(p.peers, node.identity)
	holdSource(t, reserve)()
	if node.probes.Load() != 1 {
		t.Fatal("cache eviction forced same-egress verification")
	}
	for range cap(p.verifyProbes) {
		p.verifyProbes <- struct{}{}
	}
	scope.Generation++
	old := reserve()
	scope.Generation++
	current := reserve()
	if old.CheckDone == nil || current.CheckDone == nil || old.CheckDone == current.CheckDone {
		t.Fatal("second egress change reused an obsolete check")
	}
	for range cap(p.verifyProbes) {
		<-p.verifyProbes
	}
	<-current.CheckDone
	defer holdSource(t, reserve)()
	<-old.CheckDone
	defer holdSource(t, reserve)()
	if len(p.peers) != 0 || len(p.registrations.active) != 1 {
		t.Fatal("recovery resurrected discovery or duplicated a reservation")
	}
	for key := range p.registrations.active {
		if key.generation != scope.Generation {
			t.Fatal("late check restored the old egress")
		}
	}
}

func TestPublishedBindingRejectsReplacementSigningKey(t *testing.T) {
	now := time.Now()
	scope := Scope{Origin: "https://share.example", Generation: 1}
	node := newFakeCommunityNode(t, "a.example.org", 1, scope.Origin, now, true)
	p := New("", insecureLocalPolicy(node.server).CommunityClient(), func() time.Time { return now }, diagnostics.Sink{})
	defer p.Close()
	if !p.accept(node.gossip, "seed") {
		t.Fatal("seed rejected")
	}
	reserve := prepareSource(t, p, &scope, node)
	holdSource(t, reserve)()
	scope.Generation++
	delete(p.peers, node.identity)
	node.live = envelopeWithSeed(t, 2, node.identity, serviceauthority.DescriptorDomain, now, 5*time.Minute, serviceauthority.RelayAnonymous)
	if !p.accept(envelopeWithSeed(t, 2, node.identity, serviceauthority.GossipDomain, now, 24*time.Hour, serviceauthority.RelayAnonymous), "seed") {
		t.Fatal("replacement rejected")
	}
	fresh := prepareSource(t, p, &scope, node)
	check := reserve()
	if check.CheckDone == nil || check.Release != nil {
		t.Fatal("old route borrowed a replacement's proof")
	}
	<-check.CheckDone
	if failed := reserve(); failed.Failure == nil || failed.RetryAfter <= 0 || failed.Release != nil {
		t.Fatalf("failed check must back off without a slot: %+v", failed)
	}
	holdSource(t, fresh)()
}
