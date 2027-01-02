package relayv2_test

import (
	"bytes"
	"context"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/coder/websocket"

	"github.com/windshare/windshare/adapters/filesystem"
	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/core/link"
	"github.com/windshare/windshare/core/pairing"
	"github.com/windshare/windshare/core/pairing/wire"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/internal/testoutputroot"
	v2 "github.com/windshare/windshare/relay/protocol/v2"
	"github.com/windshare/windshare/transport/relayv2"
)

func receivePickup(t *testing.T, ctx context.Context, app *engine.Engine, frontend string, code pairing.Code, expected link.Link) link.Link {
	t.Helper()
	intent, cancel := context.WithCancel(ctx)
	defer cancel()
	var retained link.Link
	err := app.Pickup(intent, engine.PickupRequest{
		Frontend: frontend, Code: code,
		Accept: func(got link.Link) bool {
			if retained.ReadSecret != nil {
				t.Fatal("duplicate pickup")
			}
			retained = got
			cancel() // Navigating to the share must not cancel WSP5.
			return true
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	want, err1 := expected.EncodePortable()
	defer clear(want)
	actual, err2 := retained.EncodePortable()
	defer clear(actual)
	if err1 != nil || err2 != nil || !bytes.Equal(actual, want) {
		t.Fatal("pickup lost the published capability")
	}
	return retained
}

func retryPickupDownload(t *testing.T, ctx context.Context, sender *engine.ShareTask, expected link.Link, proxy *pickupProxy) {
	t.Helper()
	var online atomic.Bool
	app, err := engine.New(engine.Config{Receive: engine.ReceiveDependencies{
		Recovery: engine.ReceiveRecoverySettings{Clock: &recoveryClock{}},
		ReceiverDial: func(ctx context.Context, config engine.ReceiveDialRequest) (engine.ReceiveConnection, error) {
			if !online.Load() {
				return nil, context.DeadlineExceeded
			}
			id, err := v2.ShareIDFromBytes(config.ShareID)
			if err != nil {
				return nil, err
			}
			return relayset.DialReceiver(ctx, relayv2.ReceiverConfig{RelayBaseURL: config.RelayBaseURL, ShareID: id})
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := app.Close(ctx); err != nil {
			t.Error(err)
		}
	}()
	generation, err := sender.OpenPairing(ctx, engine.SinglePickup)
	if err != nil {
		t.Fatal(err)
	}
	code, err := sender.PairingCode(generation)
	if err != nil {
		t.Fatal(err)
	}
	before := proxy.discoveries.Load()
	proxy.dropDelivery.Store(true)
	retained := receivePickup(t, ctx, app, proxy.frontend, code, expected)
	if proxy.dropDelivery.Load() {
		t.Fatal("pickup bypassed the assigned service")
	}
	defer clear(retained.ReadSecret)
	waitPickup(t, ctx, sender, func(s engine.PairingStatus) bool { return s.Phase == engine.PairingConfirmed && s.Confirmed == 1 })
	first, err := app.OpenReceiveSession(ctx, engine.ReceiveSessionRequest{
		Capability: retained, Connectivity: engine.ConnectivityRelayOnly,
	})
	if err != nil {
		t.Fatal(err)
	}
	result, err := first.Wait(ctx)
	if err != nil || !engine.IsReceiveWaitExpired(result.Err) {
		t.Fatal("first JOIN did not time out", err, result.Err)
	}
	online.Store(true)
	root := testoutputroot.New(t)
	download, err := app.StartReceive(ctx, engine.ReceiveRequest{
		Capability: retained, Connectivity: engine.ConnectivityRelayOnly,
		Output: filesystem.FilesystemOutput{RootPath: root.RootPath, CreateRoot: true}, Destination: root.RootPath,
	})
	if err != nil {
		t.Fatal(err)
	}
	completed, err := download.Wait(ctx)
	if err != nil || completed.Outcome != engine.OutcomeSuccess {
		t.Fatal("download after timeout", err, completed.Err)
	}
	data, err := os.ReadFile(filepath.Join(root.RootPath, "pickup.txt"))
	if err != nil || string(data) != "native pickup" || proxy.discoveries.Load() != before+1 {
		t.Fatal("lost download or rediscovered service during retry", err)
	}
}

func dropPickupDelivery(t *testing.T, w http.ResponseWriter, r *http.Request, endpoint *url.URL) {
	t.Helper()
	receiver, err := websocket.Accept(w, r, nil)
	if err != nil {
		t.Error(err)
		return
	}
	defer receiver.CloseNow()
	ctx, cancel := context.WithTimeout(r.Context(), recoveryIntegrationTimeout)
	defer cancel()
	service, _, err := websocket.Dial(ctx, endpoint.String()+r.URL.Path, nil)
	if err != nil {
		t.Error(err)
		return
	}
	defer service.CloseNow()
	for _, direction := range [][2]*websocket.Conn{{receiver, service}, {service, receiver}, {receiver, service}} {
		kind, data, err := direction[0].Read(ctx)
		if err == nil {
			err = direction[1].Write(ctx, kind, data)
		}
		if err != nil {
			t.Error("forward pickup handshake", err)
			return
		}
	}
	_, raw, err := service.Read(ctx)
	event, parseErr := wire.ParseJoinEvent(raw)
	if _, ok := event.(wire.Delivery); !ok || err != nil || parseErr != nil {
		t.Error("expected committed WSP4", err, parseErr)
	}
}
