package community

import (
	"fmt"
	"net/http"
	"net/netip"
	"testing"
	"time"

	"github.com/windshare/windshare/connectivity/publicdial"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/serviceauthority"
)

type delegatedPeerClient struct{ *publicdial.CommunityClient }

func (c delegatedPeerClient) DoObserved(req *http.Request) (*http.Response, publicdial.Peer, error) {
	resp, _, err := c.CommunityClient.DoObserved(req)
	return resp, publicdial.Peer{Route: publicdial.ExplicitProxy}, err
}

func TestCommunitySourceLimits(t *testing.T) {
	active := make(sourceSet)
	add := func(host string, generation uint64) bool {
		return active.add(quotaKey{generation: generation, identity: host, site: quotaSite(host)})
	}
	for i := range maxPeersPerSite {
		if !add(fmt.Sprintf("n%d.Example.co.uk.", i), 1) {
			t.Fatal("site refused before limit")
		}
	}
	if add("next.example.co.uk", 1) {
		t.Fatal("subdomains escaped site limit")
	}
	for i := range maxDelegatedPeers - maxPeersPerSite {
		if !add(fmt.Sprintf("relay%d.example", i), 1) {
			t.Fatal("delegated pool refused before limit")
		}
	}
	if add("extra.example", 1) || !add("extra.example", 2) {
		t.Fatal("delegated limit must be global within a generation")
	}
	for _, prefix := range []string{"8.8.8.", "2001:4860:1234::"} {
		for i := range maxPeersPerPrefix + 1 {
			ip := netip.MustParseAddr(fmt.Sprintf("%s%d", prefix, i+1))
			if active.add(quotaKey{generation: 1, identity: ip.String(), ip: ip}) != (i < maxPeersPerPrefix) {
				t.Fatalf("wrong prefix limit at %s", ip)
			}
		}
	}
}

func TestRegistrationQuotaPreservesStandbyProof(t *testing.T) {
	for _, route := range []publicdial.Route{publicdial.DirectPublic, publicdial.ExplicitProxy} {
		t.Run(string(route), func(t *testing.T) {
			now := time.Now()
			scope := Scope{Origin: "https://share.example", Generation: 1}
			a := newFakeCommunityNode(t, "a.example.org", 1, scope.Origin, now, true)
			b := newFakeCommunityNode(t, "b.example.org", 2, scope.Origin, now, true)
			c := newFakeCommunityNode(t, "c.example.org", 3, scope.Origin, now, true)
			client := insecureLocalPolicy(a.server).CommunityClient()
			var observed Client = client
			if route == publicdial.ExplicitProxy {
				observed = delegatedPeerClient{client}
			}
			p := New("", observed, func() time.Time { return now }, diagnostics.Sink{})
			defer p.Close()
			for _, node := range []*fakeCommunityNode{a, b, c} {
				if !p.accept(node.gossip, "seed") {
					t.Fatal(node.identity)
				}
			}
			reserve := func(node *fakeCommunityNode) (func(), <-chan struct{}) {
				t.Helper()
				acquire, err := p.Registration(t.Context(), scope, node.identity)
				if err != nil {
					t.Fatal(err)
				}
				return acquire()
			}
			first, _ := reserve(a)
			sibling, _ := reserve(a)
			second, _ := reserve(b)
			defer second()
			release, wait := reserve(c)
			if release != nil || wait == nil {
				t.Fatal("third distinct endpoint bypassed quota")
			}
			first()
			select {
			case <-wait:
				t.Fatal("one share released another share's slot")
			default:
			}
			sibling()
			select {
			case <-wait:
			default:
				t.Fatal("last owner did not wake standby")
			}
			release, wait = reserve(c)
			if release == nil || wait != nil || c.probes.Load() != 1 {
				t.Fatalf("standby was blocked or re-probed: %d", c.probes.Load())
			}
			release()
			got := p.Candidates(scope)
			if len(got) != 3 || !got[2].Verified || got[2].ProbeFailed || !got[2].CooldownUntil.IsZero() {
				t.Fatalf("local quota leaked into verification: %+v", got)
			}
		})
	}
}

func TestOldOriginCannotBlockVerifiedStandby(t *testing.T) {
	now := time.Now()
	first := Scope{Origin: "https://one.example", Generation: 1}
	second := Scope{Origin: "https://two.example", Generation: 1}
	a := newFakeCommunityNode(t, "a.example.org", 1, first.Origin, now, true)
	b := newFakeCommunityNode(t, "b.example.org", 2, first.Origin, now, true)
	c := newFakeCommunityNode(t, "c.example.org", 3, second.Origin, now, true)
	p := New("", delegatedPeerClient{insecureLocalPolicy(a.server).CommunityClient()}, func() time.Time { return now }, diagnostics.Sink{})
	defer p.Close()
	for _, node := range []*fakeCommunityNode{a, b} {
		if !p.accept(node.gossip, "seed") || p.Verify(t.Context(), first, node.identity) != nil {
			t.Fatal(node.identity)
		}
		if err := p.Verify(t.Context(), second, node.identity); err == nil {
			t.Fatal("second Origin must be refused")
		}
	}
	if !p.accept(c.gossip, "seed") {
		t.Fatal(c.identity)
	}
	reserve, err := p.Registration(t.Context(), second, c.identity)
	if err != nil {
		t.Fatal(err)
	}
	release, _ := reserve()
	if release == nil {
		t.Fatal("old proof consumed a registration slot")
	}
	defer release()
	if got := p.Candidates(second); len(got) != 1 || got[0].Identity != c.identity || !got[0].Verified || got[0].ProbeFailed {
		t.Fatalf("second Origin: %+v", got)
	}
	if got := p.Candidates(first); len(got) != 3 || !got[0].Verified || !got[1].Verified || got[2].Verified {
		t.Fatalf("first Origin: %+v", got)
	}
	p.RecordOriginForbidden(first, a.identity)
	if !p.peers[a.identity].host.until.After(now) {
		t.Fatal("403 discarded the live key binding")
	}
}

func TestStandbyProofCannotPinCache(t *testing.T) {
	now := time.Now()
	peers := make(map[string]peer)
	for i := range maxPeersPerSite + 1 {
		id := fmt.Sprintf("wss://n%d.example.com/v2/ws", i)
		peers[id] = peer{
			d:       serviceauthority.GossipDescriptor{RelayEndpoint: id, ExpiresAt: uint64(now.Add(time.Hour).Unix())},
			host:    hostObservation{generation: 1, until: now.Add(time.Minute), delegatedSite: "example.com"},
			origins: map[string]time.Time{"https://front.example": now.Add(time.Minute)},
		}
	}
	id := evictionCandidate(peers, now)
	if id == "" {
		t.Fatal("standby pinned cache")
	}
	delete(peers, id)
	if evictionCandidate(peers, now) != "" {
		t.Fatal("healthy peers lost cache protection below quota")
	}
}
