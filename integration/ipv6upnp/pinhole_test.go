//go:build linux && ipv6lab

// Package ipv6upnp verifies a real IGDv2 firewall between isolated WebRTC peers.
package ipv6upnp

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"os"
	"strings"
	"testing"
	"time"

	pion "github.com/pion/webrtc/v4"
	"github.com/windshare/windshare/connectivity/networkstate"
	"github.com/windshare/windshare/connectivity/pionpeer"
	r "github.com/windshare/windshare/connectivity/reachability"
	"github.com/windshare/windshare/connectivity/reachability/gateway"
	"github.com/windshare/windshare/connectivity/reachability/gateway/upnp"
	"github.com/windshare/windshare/connectivity/socketauthority"
)

const (
	senderIP   = "2001:db9:1::20"
	receiverIP = "2001:db9:2::10"
	payload    = "windshare-udp6"
	timeout    = 8 * time.Second
)

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// Shared files carry signaling only. The peers have separate network stacks.
func receive(t *testing.T, name string) string {
	t.Helper()
	end := time.Now().Add(timeout)
	for time.Now().Before(end) {
		data, err := os.ReadFile("/tmp/" + name)
		if err == nil {
			return string(data)
		}
		if !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s", name)
	return ""
}

func publish(t *testing.T, name, value string) {
	t.Helper()
	path := "/tmp/" + name
	check(t, os.WriteFile(path+".tmp", []byte(value), 0600))
	check(t, os.Rename(path+".tmp", path))
}

func newPeer(t *testing.T, address string) (*pionpeer.Connection, netip.AddrPort) {
	t.Helper()
	// Keep the evidence specific to the leased UDP endpoint.
	sockets := socketauthority.New(socketauthority.Config{ListenTCP: func(string, string) (net.Listener, error) { return nil, r.ErrUnavailable }})
	t.Cleanup(func() { _ = sockets.Close() })
	lease, err := sockets.Acquire([16]byte{1}, 1, [16]byte{2}, []netip.Addr{netip.MustParseAddr(address)})
	check(t, err)
	t.Cleanup(func() { _ = lease.Close() })
	pc, err := pionpeer.NewPeerConnection(pion.Configuration{}, pionpeer.AttemptConfig{
		ProtocolSessionID: lease.SessionID(), PeerPathID: lease.PathID(), NetworkGenerationID: lease.GenerationID(), SocketLease: lease,
	})
	check(t, err)
	t.Cleanup(func() { _ = pc.Close() })
	return pc, lease.Endpoints()[0]
}

func signal(t *testing.T, pc *pionpeer.Connection, sdp pion.SessionDescription, local netip.AddrPort) {
	t.Helper()
	done := pion.GatheringCompletePromise(pc.PeerConnection)
	check(t, pc.SetLocalDescription(sdp))
	select {
	case <-done:
	case <-time.After(timeout):
		t.Fatal("ICE gathering timed out")
	}
	raw := pc.LocalDescription().SDP
	if !strings.Contains(raw, local.Addr().String()) || strings.Contains(raw, "typ srflx") {
		t.Fatal("expected IPv6 host candidate")
	}
	publish(t, sdp.Type.String(), raw)
}

func TestReceiver(t *testing.T) {
	pc, local := newPeer(t, receiverIP)
	got := make(chan string, 1)
	pc.OnDataChannel(func(dc *pion.DataChannel) {
		dc.OnMessage(func(m pion.DataChannelMessage) { got <- string(m.Data) })
	})
	check(t, pc.SetRemoteDescription(pion.SessionDescription{Type: pion.SDPTypeOffer, SDP: receive(t, "offer")}))
	answer, err := pc.CreateAnswer(nil)
	check(t, err)
	signal(t, pc, answer, local)
	select {
	case msg := <-got:
		if msg != payload {
			t.Fatal("unexpected payload")
		}
		publish(t, "received", msg)
	case <-time.After(timeout):
		t.Fatal("no WebRTC payload")
	}
}

func TestSender(t *testing.T) {
	pc, local := newPeer(t, senderIP)
	channel, err := pc.CreateDataChannel("pinhole", nil)
	check(t, err)
	opened := make(chan struct{})
	channel.OnOpen(func() { close(opened) })
	offer, err := pc.CreateOffer(nil)
	check(t, err)
	signal(t, pc, offer, local)
	check(t, pc.SetRemoteDescription(pion.SessionDescription{Type: pion.SDPTypeAnswer, SDP: receive(t, "answer")}))
	receive(t, "blocked")
	select {
	case <-opened:
		t.Fatal("connected before AddPinhole")
	default:
	}
	openFirewall(t, local)
	select {
	case <-opened:
	case <-time.After(timeout):
		t.Fatal("ICE did not connect after AddPinhole")
	}
	pair, ok := pc.SelectedPair()
	if !ok || pair.Protocol != "udp" || pair.LocalAddress != senderIP || pair.LocalPort != local.Port() || pair.RemoteAddress != receiverIP {
		t.Fatalf("unexpected pair %+v", pair)
	}
	check(t, channel.SendText(payload))
	if receive(t, "received") != payload {
		t.Fatal("missing delivery confirmation")
	}
	t.Logf("UDP6 host pair %s to %s carried WebRTC payload", local, pair.RemoteAddress)
}

func openFirewall(t *testing.T, local netip.AddrPort) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), timeout)
	defer cancel()
	snapshot, _, err := networkstate.NewMonitor(nil, 0).Poll(ctx, time.Now())
	check(t, err)
	for _, candidate := range gateway.Defaults(snapshot, func(e r.Event) { t.Log(e.Kind, e.GatewayID, e.Error) }) {
		auto, ok := candidate.(*upnp.Auto)
		if !ok || !auto.Gateway.Is6() {
			continue
		}
		req := r.Request{Endpoint: r.Endpoint{Generation: snapshot.GenerationID(), Egress: auto.Egress, Local: local, Protocol: r.UDP}, Lifetime: time.Minute}
		t.Logf("discover from %s via %s, control from %s", auto.DiscoveryLocal, auto.Gateway, local.Addr())
		result := auto.Create(ctx, req)
		check(t, result.Err)
		lease := result.Lease
		t.Cleanup(func() {
			cleanup, stop := context.WithTimeout(context.Background(), timeout)
			defer stop()
			check(t, auto.Delete(cleanup, req, lease))
		})
		if lease.External != local || lease.Kind != "ipv6-pinhole" {
			t.Fatal(lease)
		}
		check(t, auto.Renew(ctx, req, lease).Err)
		return
	}
	t.Fatal("no IPv6 UPnP route", snapshot.Routes(), snapshot.Addresses())
}
