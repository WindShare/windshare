package pionpeer

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/pion/ice/v4"
	pion "github.com/pion/webrtc/v4"
	"github.com/windshare/windshare/connectivity/socketauthority"
	"golang.org/x/net/dns/dnsmessage"
)

type testResolver struct {
	query  func(context.Context, string) (netip.Addr, error)
	calls  atomic.Int32
	closed atomic.Bool
}

func (r *testResolver) QueryAddr(ctx context.Context, name string) (dnsmessage.ResourceHeader, netip.Addr, error) {
	r.calls.Add(1)
	ip, err := r.query(ctx, name)
	return dnsmessage.ResourceHeader{}, ip, err
}

func (r *testResolver) Close() error {
	r.closed.Store(true)
	return nil
}

func (r *testResolver) open() (hostResolver, error) { return r, nil }

func TestSelectedMulticastHostWithReflexiveCandidate(t *testing.T) {
	authority := socketauthority.New(socketauthority.Config{})
	t.Cleanup(func() { _ = authority.Close() })
	left := testConnection(t, testLease(t, authority, 1, "127.0.0.1"), nil, nil)
	right := testConnection(t, testLease(t, authority, 2, "127.0.0.1"), nil, nil)
	target := right.lease.Endpoints()[0]
	resolver := &testResolver{query: func(_ context.Context, name string) (netip.Addr, error) {
		if name != "browser.local" {
			return netip.Addr{}, errors.New("unexpected query")
		}
		return target.Addr(), nil
	}}
	left.remoteHosts.resolver = sync.OnceValues(resolver.open)
	// Give the offerer both destinations before allowing a LAN check. The
	// answerer learns the reverse path from that check, as a peer-reflexive pair.
	handshake := beginPayloadHandshake(t, left, right, func(pion.ICECandidateInit) bool { return false })
	add := func(raw string) {
		t.Helper()
		if err := left.AddICECandidate(pion.ICECandidateInit{Candidate: raw}); err != nil {
			t.Fatal(err)
		}
	}
	desc := *left.RemoteDescription()
	session, err := desc.Unmarshal()
	if err != nil {
		t.Fatal(err)
	}
	ufrag, ok := session.MediaDescriptions[0].Attribute("ice-ufrag")
	if !ok {
		t.Fatal("missing remote ICE generation")
	}
	add("candidate:4 1 udp 1234 stale.local 5454 typ host ufrag obsolete")
	add(fmt.Sprintf("candidate:2 1 udp 1677734911 127.0.0.2 %d typ srflx raddr 0.0.0.0 rport 0", target.Port()))
	add(fmt.Sprintf("candidate:1 1 udp 2130706431 browser.local %d typ host ufrag %s", target.Port(), ufrag))
	handshake.verify(t)
	check := func() {
		t.Helper()
		facts, ok := left.SelectedPair()
		if !ok || facts.RemoteAddress != "browser.local" || facts.RemotePort != target.Port() || facts.DestinationIP() != target.Addr() {
			t.Fatalf("selected endpoint lost: %+v", facts)
		}
	}
	check()
	add("candidate:3 1 udp 1677734911 127.0.0.3 54321 typ host")
	check()
	if err := left.Close(); err != nil {
		t.Fatal(err)
	}
	if resolver.calls.Load() != 1 || !resolver.closed.Load() {
		t.Fatal("unexpected query or resolver outlived the connection")
	}
}

func TestRemoteHostsResolveIndependently(t *testing.T) {
	first := netip.MustParseAddr("192.0.2.3")
	second := netip.MustParseAddr("192.0.2.4")
	release := make(chan struct{})
	resolver := &testResolver{query: func(ctx context.Context, name string) (netip.Addr, error) {
		if name == "first.local" {
			select {
			case <-release:
				return first, nil
			case <-ctx.Done():
				return netip.Addr{}, ctx.Err()
			}
		}
		return second, nil
	}}
	added := make(chan pion.ICECandidateInit, 3)
	c := &Connection{remoteHosts: newRemoteHosts([16]byte{}, func(i pion.ICECandidateInit) error {
		added <- i
		return nil
	}, resolver.open)}
	t.Cleanup(c.remoteHosts.close)
	for _, name := range []string{"first.local", "second.local", "first.local"} {
		raw := "candidate:1 1 udp 1234 " + name + " 5454 typ host ufrag abcd"
		c.remoteHosts.enqueue(multicastHost(pion.ICECandidateInit{Candidate: raw}))
	}
	selectRemote := func(name string, expected netip.Addr) PairFacts {
		t.Helper()
		candidate, err := ice.UnmarshalCandidate(await(t, added).Candidate)
		if err != nil {
			t.Fatal(err)
		}
		if ext, ok := candidate.GetExtension("ufrag"); !ok || ext.Value != "abcd" {
			t.Fatal("lost the remote generation")
		}
		facts := c.candidatePairFacts(&pion.ICECandidatePair{
			Local: &pion.ICECandidate{Address: "192.0.2.1", Protocol: pion.ICEProtocolUDP},
			Remote: &pion.ICECandidate{Typ: pion.ICECandidateTypeHost, Address: candidate.Address(),
				Port: uint16(candidate.Port()), Component: candidate.Component(), Foundation: candidate.Foundation()},
		})
		if facts.RemoteAddress != name || facts.DestinationIP() != expected {
			t.Fatalf("wrong endpoint: %+v", facts)
		}
		return facts
	}
	previous := selectRemote("second.local", second)
	close(release)
	selectRemote("first.local", first)
	selectRemote("first.local", first)
	if previous.DestinationIP() != second || resolver.calls.Load() != 2 {
		t.Fatal("a late result changed an earlier selection or repeated its lookup")
	}
}

func TestRemoteHostsCancelBeforeClose(t *testing.T) {
	started := make(chan struct{})
	resolver := &testResolver{query: func(ctx context.Context, _ string) (netip.Addr, error) {
		close(started)
		<-ctx.Done()
		return netip.MustParseAddr("192.0.2.3"), nil
	}}
	r := newRemoteHosts([16]byte{}, func(pion.ICECandidateInit) error {
		t.Error("late candidate escaped after cancellation")
		return nil
	}, resolver.open)
	init := pion.ICECandidateInit{Candidate: "candidate:1 1 udp 1234 peer.local 5454 typ host"}
	r.enqueue(multicastHost(init))
	await(t, started)
	r.close()
	r.enqueue(multicastHost(init))
	if !resolver.closed.Load() {
		t.Fatal("resolver leaked after shutdown")
	}
}

func TestMulticastTimeoutDoesNotPoisonLaterTrickle(t *testing.T) {
	peer := netip.MustParseAddr("2001:db8::3")
	var timedOut bool
	resolver := &testResolver{query: func(context.Context, string) (netip.Addr, error) {
		if !timedOut {
			timedOut = true
			return netip.Addr{}, context.DeadlineExceeded
		}
		return peer, nil
	}}
	added := make(chan string, 2)
	r := newRemoteHosts([16]byte{}, func(init pion.ICECandidateInit) error {
		added <- init.Candidate
		return nil
	}, resolver.open)
	t.Cleanup(r.close)
	host := multicastHost(pion.ICECandidateInit{Candidate: "candidate:1 1 tcp 1234 peer.local 5454 typ host tcptype passive"})
	r.enqueue(host)
	r.workers.Wait()
	if len(added) != 0 {
		t.Fatal("submitted a failed lookup")
	}
	r.enqueue(host)
	candidate, err := ice.UnmarshalCandidate(await(t, added))
	if err != nil || candidate.Address() != peer.String() || candidate.NetworkType() != ice.NetworkTypeTCP6 || candidate.TCPType() != ice.TCPTypePassive {
		t.Fatalf("lost remote TCP endpoint after retry: %v %v", candidate, err)
	}
}

func TestUnknownRemoteHasNoRouteEvidence(t *testing.T) {
	for _, facts := range []PairFacts{
		{RemoteAddress: "browser.local", RemotePort: 5454},
		{RemoteAddress: "192.0.2.4"},
		{RemoteAddress: "browser.local", resolvedRemote: netip.MustParseAddr("192.0.2.4")},
	} {
		if facts.DestinationIP().IsValid() {
			t.Fatal("incomplete pair provided route evidence", facts)
		}
	}
}

func TestInlineMulticastHostsFollowBundle(t *testing.T) {
	desc := pion.SessionDescription{SDP: strings.Join([]string{
		"v=0", "o=- 1 2 IN IP4 127.0.0.1", "s=-", "t=0 0", "a=group:BUNDLE data spare",
		"m=application 9 UDP/DTLS/SCTP webrtc-datachannel", "a=mid:spare",
		"a=candidate:1 1 udp 1234 unused.local 5555 typ host",
		"m=application 9 UDP/DTLS/SCTP webrtc-datachannel", "a=mid:data",
		"a=candidate:2 1 udp 1234 browser.local 5454 typ host",
		"a=candidate:3 1 udp 1234 192.0.2.2 5454 typ srflx",
		"a=candidate:4 1 tcp 1234 browser.local 9 typ host tcptype active", "",
	}, "\r\n")}
	hosts, err := detachMulticastHosts(&desc)
	if err != nil || len(hosts) != 1 || hosts[0].parsed.Address() != "browser.local" || hosts[0].parsed.Port() != 5454 {
		t.Fatalf("wrong inline candidates: %+v %v", hosts, err)
	}
	if !strings.Contains(desc.SDP, "192.0.2.2") || !strings.Contains(desc.SDP, "unused.local") || strings.Contains(desc.SDP, "browser.local 5454") {
		t.Fatal("wrong candidates delegated to ICE")
	}
}
