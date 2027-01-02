package relayv2_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/coder/websocket"

	"github.com/windshare/windshare/core/link"
	"github.com/windshare/windshare/core/liveshare"
	"github.com/windshare/windshare/core/networkendpoint"
	"github.com/windshare/windshare/core/pairing"
	"github.com/windshare/windshare/core/pairing/wire"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/relayprofile"
	"github.com/windshare/windshare/osfs"
)

func TestNativePickup(t *testing.T) {
	trace, urls := startNativeRelays(t, 1)
	ctx, cancel := context.WithTimeout(t.Context(), recoveryIntegrationTimeout)
	defer cancel()
	profile := relayprofile.Candidate{PublicURL: urls[0]}
	relay, err := networkendpoint.NormalizeRelay(profile.PublicURL)
	if err != nil {
		t.Fatal(err)
	}
	base, err := networkendpoint.RelayHTTPBase(relay.DialURL)
	if err != nil {
		t.Fatal(err)
	}
	proxy := newPickupProxy(t, base)
	application, err := engine.New(engine.Config{})
	if err != nil {
		t.Fatal(err)
	}
	trace.RequireCleanup(t, "pickup engine", application.Close)
	filename := filepath.Join(t.TempDir(), "pickup.txt")
	if err := os.WriteFile(filename, []byte("native pickup"), 0600); err != nil {
		t.Fatal(err)
	}
	sender, err := application.StartShare(ctx, engine.ShareRequest{
		Frontend:    proxy.frontend,
		RelayIntent: relayprofile.UseExplicit([]relayprofile.Candidate{profile}),
		Source: liveshare.FileSourceFactoryFunc(func(ctx context.Context, source liveshare.FileSourceContext) (liveshare.FileSource, error) {
			return osfs.NewSelectedFileSource(ctx, osfs.SelectedCatalogSourceConfig{
				Paths: []string{filename}, SyntheticRoot: source.SyntheticRoot, Identities: osfs.CatalogIdentitySourceFunc(source.NewIdentity),
			})
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	ready, err := sender.Ready(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(proxy.senders) != 0 || proxy.discoveries.Load() != 0 || sender.PairingStatus().Generation != 0 {
		t.Fatal("ordinary share opened a pairing service")
	}

	// A frontend without a declaration must leave the published share live.
	if _, err := sender.OpenPairing(ctx, engine.SinglePickup); !errors.Is(err, engine.ErrPairingService) ||
		len(proxy.senders) != 0 || proxy.discoveries.Load() != 1 || sender.State() != engine.TaskRunning {
		t.Fatal("unsupported pickup affected ordinary sharing or dialed a fallback", err)
	}
	generation, err := sender.OpenPairing(ctx, engine.SinglePickup)
	if err != nil {
		t.Fatal(err)
	}
	if page, err := sender.PickupURL(); err != nil || page != proxy.frontend+"/p" || proxy.discoveries.Load() != 2 {
		t.Fatal("sender did not discover the published frontend", err)
	}
	service, err := application.ResolvePickup(ctx, ready.Frontend)
	if err != nil || service.BaseURL != proxy.frontend+"/v2/pairing" {
		t.Fatal("receiver discovery", err)
	}
	native, err := application.ResolvePickup(ctx, base.String())
	if err != nil {
		t.Fatal(err)
	}
	code, err := sender.PairingCode(generation)
	if err != nil {
		t.Fatal(err)
	}
	socket := proxy.nextSender(t, ctx)
	binding, err := pairing.NewContext(service.BaseURL, code.Slot())
	if err != nil {
		t.Fatal(err)
	}
	// Both attempts have WSP2 before either submits a valid proof.
	a := startPickup(t, ctx, native, binding, code)
	b := startPickup(t, ctx, native, binding, code)
	a.submit(t, ctx)
	b.submit(t, ctx)
	first, second := a.read(t, ctx), b.read(t, ctx)
	if _, ok := second.(wire.Delivery); ok {
		a = b
		first, second = second, first
	}
	dropped, ok := first.(wire.Delivery)
	if !ok {
		t.Fatalf("missing committed delivery: %T, %T", first, second)
	}
	if _, ok := second.(wire.Refused); !ok {
		t.Fatalf("second session received %T", second)
	}
	if sender.PairingStatus().Phase != engine.PairingConsumed {
		t.Fatal("authorization did not consume offer")
	}
	if err := socket.Close(); err != nil {
		t.Fatal(err)
	}
	proxy.nextSender(t, ctx)
	waitPickup(t, ctx, sender, func(s engine.PairingStatus) bool { return !s.Suspended && s.Phase == engine.PairingConsumed })
	// Simulate a receiver that never saw any part of WSP4.
	resumed := joinSocket(t, ctx, native)
	resumed.send(t, ctx, mustPickupFrame(wire.Rejoin(code.Slot(), a.id)))
	proof, ok := resumed.read(t, ctx).(wire.RecoveryProof)
	if !ok {
		t.Fatal("missing recovery proof")
	}
	recovery, err := a.delivery.BeginRecovery(proof.Proof)
	if err != nil {
		t.Fatal(err)
	}
	defer recovery.Destroy()
	resumed.send(t, ctx, mustPickupFrame(wire.Recover(recovery.Request())))
	restored, ok := resumed.read(t, ctx).(wire.Delivery)
	if !ok || !bytes.Equal(dropped.Payload, restored.Payload) {
		t.Fatal("recovery changed committed delivery")
	}
	opened, err := recovery.Open(restored.Payload)
	if err != nil {
		t.Fatal(err)
	}
	resumed.accept(t, ctx, opened, ready.Capability)
	waitPickup(t, ctx, sender, func(s engine.PairingStatus) bool { return s.Phase == engine.PairingConfirmed && s.Confirmed == 1 })

	reusable, err := sender.OpenPairing(ctx, engine.ReusablePickup)
	if err != nil {
		t.Fatal(err)
	}
	for i := uint64(1); i <= 2; i++ {
		digits, err := sender.PairingCode(reusable)
		if err != nil {
			t.Fatal(err)
		}
		got := receivePickup(t, ctx, application, ready.Frontend, digits, ready.Capability)
		clear(got.ReadSecret)
		waitPickup(t, ctx, sender, func(s engine.PairingStatus) bool { return s.Confirmed == i && s.Phase == engine.PairingActive })
	}
	replacement, err := sender.OpenPairing(ctx, engine.SinglePickup)
	if err != nil {
		t.Fatal(err)
	}
	sender.ClosePairing(reusable)
	if _, err := sender.PairingCode(reusable); !errors.Is(err, pairing.ErrInactive) {
		t.Fatal("old offer retained code")
	}
	if _, err := sender.PairingCode(replacement); err != nil {
		t.Fatal("stale close withdrew replacement", err)
	}
	sender.ClosePairing(replacement)
	if sender.PairingStatus().Phase != engine.PairingClosed || sender.State() != engine.TaskRunning {
		t.Fatal("pickup closure affected share")
	}
	retryPickupDownload(t, ctx, sender, ready.Capability, proxy)
	sender.StopShare()
	if result, err := sender.Wait(ctx); err != nil || result.FailureClass != engine.FailureNone {
		t.Fatal("share settlement", err, result.FailureClass)
	}
	trace.RequireSuccess(t)
}

type pickupProxy struct {
	frontend     string
	senders      chan io.Closer
	discoveries  atomic.Int32
	dropDelivery atomic.Bool
}

func newPickupProxy(t *testing.T, endpoint *url.URL) *pickupProxy {
	t.Helper()
	p := &pickupProxy{senders: make(chan io.Closer, 4)}
	var upgrades atomic.Int32
	upstream := httputil.NewSingleHostReverseProxy(endpoint)
	upstream.ModifyResponse = func(r *http.Response) error {
		if r.StatusCode == http.StatusSwitchingProtocols && r.Request.URL.Path == "/v2/pairing/sender" {
			select {
			case p.senders <- r.Body:
			default:
				return errors.New("too many sender connections")
			}
		}
		return nil
	}
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/.well-known/windshare" && p.discoveries.Add(1) == 1 {
			http.NotFound(w, r)
			return
		}
		// Losing the first reconnect must preserve the consumed code and
		// its committed delivery until the original receiver returns.
		if r.URL.Path == "/v2/pairing/sender" && upgrades.Add(1) == 2 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if r.URL.Path == "/v2/pairing/join" {
			if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
				t.Error("pickup sent credentials")
			}
			if p.dropDelivery.Swap(false) {
				dropPickupDelivery(t, w, r, endpoint)
				return
			}
		}
		upstream.ServeHTTP(w, r)
	}))
	t.Cleanup(proxy.Close)
	p.frontend = proxy.URL
	return p
}

func (p *pickupProxy) nextSender(t *testing.T, ctx context.Context) io.Closer {
	t.Helper()
	select {
	case c := <-p.senders:
		return c
	case <-ctx.Done():
		t.Fatal(ctx.Err())
		return nil
	}
}

func waitPickup(t *testing.T, ctx context.Context, sender *engine.ShareTask, match func(engine.PairingStatus) bool) {
	t.Helper()
	for {
		changed := sender.Changes()
		status := sender.PairingStatus()
		if match(status) {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err(), status)
		case <-changed:
		}
	}
}

type pickupPeer struct {
	conn     *websocket.Conn
	id       wire.AttemptID
	proof    []byte
	delivery pairing.DeliveryReceiver
}

func joinSocket(t *testing.T, ctx context.Context, endpoint networkendpoint.Pairing) *pickupPeer {
	t.Helper()
	conn, _, err := websocket.Dial(ctx, endpoint.JoinURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	conn.SetReadLimit(wire.MaxJoinEvent)
	t.Cleanup(func() { _ = conn.CloseNow() })
	return &pickupPeer{conn: conn}
}

func startPickup(t *testing.T, ctx context.Context, native networkendpoint.Pairing, binding pairing.Context, code pairing.Code) *pickupPeer {
	t.Helper()
	point, receiver, err := pairing.StartReceiver(binding, code)
	if err != nil {
		t.Fatal(err)
	}
	defer receiver.Destroy()
	peer := joinSocket(t, ctx, native)
	peer.send(t, ctx, mustPickupFrame(wire.Join(code.Slot(), point)))
	answer, ok := peer.read(t, ctx).(wire.Answer)
	if !ok {
		t.Fatal("missing sender answer")
	}
	peer.id = answer.Attempt
	peer.proof, peer.delivery, err = receiver.Initiate(answer.Point)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(peer.delivery.Destroy)
	return peer
}

func mustPickupFrame(data []byte, err error) []byte {
	if err != nil {
		panic(err)
	}
	return data
}

func (p *pickupPeer) submit(t *testing.T, ctx context.Context) {
	p.send(t, ctx, mustPickupFrame(wire.Prove(p.proof)))
}

func (p *pickupPeer) send(t *testing.T, ctx context.Context, data []byte) {
	t.Helper()
	if err := p.conn.Write(ctx, websocket.MessageBinary, data); err != nil {
		t.Fatal(err)
	}
}

func (p *pickupPeer) read(t *testing.T, ctx context.Context) wire.JoinEvent {
	t.Helper()
	kind, data, err := p.conn.Read(ctx)
	if err != nil || kind != websocket.MessageBinary {
		t.Fatal("join read", err)
	}
	event, err := wire.ParseJoinEvent(data)
	if err != nil {
		t.Fatal(err)
	}
	return event
}

func (p *pickupPeer) accept(t *testing.T, ctx context.Context, opened pairing.OpenedDelivery, expected link.Link) {
	t.Helper()
	defer opened.Destroy()
	if !opened.Accept(func(got link.Link) bool {
		want, err1 := expected.EncodePortable()
		defer clear(want)
		actual, err2 := got.EncodePortable()
		defer clear(actual)
		return err1 == nil && err2 == nil && bytes.Equal(actual, want)
	}) {
		t.Fatal("pickup differed from published capability")
	}
	p.send(t, ctx, mustPickupFrame(wire.Acknowledge(opened.Receipt())))
}
