package desktop

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/relaysetup"
)

func TestControlAuthenticatesAndRecoversAfterLostCreateReply(t *testing.T) {
	a, _, starts := fixture(t)
	created := make(chan struct{})
	start := a.deps.start
	a.deps.start = func(ctx context.Context, request engine.ShareRequest) (shareTask, error) {
		task, err := start(ctx, request)
		close(created)
		return task, err
	}
	server, err := listen(a, "secret")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(server.close)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	address := "ws://" + server.address + "/control"
	for _, headers := range []http.Header{nil, {"Authorization": []string{"Bearer wrong"}}, {"Authorization": []string{"Bearer secret"}, "Origin": []string{"https://foreign.example"}}} {
		conn, response, err := websocket.Dial(ctx, address, &websocket.DialOptions{HTTPHeader: headers})
		if conn != nil {
			_ = conn.CloseNow()
		}
		if err == nil || response == nil || response.StatusCode != http.StatusUnauthorized {
			t.Fatal("unauthenticated control accepted")
		}
	}
	options := &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": []string{"Bearer secret"}}}
	conn, _, err := websocket.Dial(ctx, address, options)
	if err != nil {
		t.Fatal(err)
	}
	var initial Message
	if err := wsjson.Read(ctx, conn, &initial); err != nil {
		t.Fatal(err)
	}
	if initial.Snapshot.SessionID != "session" {
		t.Fatal("missing reconnect snapshot")
	}
	if err := wsjson.Write(ctx, conn, createRequest()); err != nil {
		t.Fatal(err)
	}
	// Wait for admission, then discard the socket without reading its reply.
	select {
	case <-created:
	case <-ctx.Done():
		t.Fatal("host did not admit creation")
	}
	_ = conn.CloseNow()
	var reply Message
	conn, _, err = websocket.Dial(ctx, address, options)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.CloseNow() }()
	if err := wsjson.Read(ctx, conn, &initial); err != nil {
		t.Fatal(err)
	}
	if len(initial.Snapshot.Shares) != 1 {
		t.Fatal("disconnect released task")
	}
	if err := wsjson.Write(ctx, conn, createRequest()); err != nil {
		t.Fatal(err)
	}
	if err := wsjson.Read(ctx, conn, &reply); err != nil {
		t.Fatal(err)
	}
	if reply.Error != nil || starts.Load() != 1 {
		t.Fatal("retry duplicated share")
	}
}

func TestObservationsStayOutOfControlQueueAndSnapshotsCarryRelayAvailability(t *testing.T) {
	a, task, _ := fixture(t)
	a.execute(createRequest())
	admitted(t, a)
	event := engine.RelayAvailability{Available: 1, Total: 1, EverReady: true}
	a.logObservation("operation", engine.Observation{TaskID: "engine:1", Event: event})
	task.mu.Lock()
	task.state.RelayAvailability = &event
	task.mu.Unlock()
	task.ready()
	snapshot := a.snapshot()
	data, err := json.Marshal(snapshot)
	if err != nil || len(data) == 0 || snapshot.Shares[0].Relay == nil ||
		snapshot.Shares[0].Relay.Available != 1 || snapshot.Shares[0].Relay.Total != 1 ||
		!snapshot.Shares[0].Relay.EverReady {
		t.Fatalf("unexpected relay availability snapshot: %+v", snapshot.Shares[0].Relay)
	}
}

func TestRelayRecoveryRepliesDoNotBlockControlOrPublishSetup(t *testing.T) {
	a, _, _ := fixture(t)
	const relay = "https://relay.example"
	entered := make(chan struct{})
	release := make(chan struct{})
	refs := []relaysetup.RevocationRef{"revoke-first", "revoke-second"}
	a.deps.retryRelayRevocations = func(ctx context.Context, received []relaysetup.RevocationRef) error {
		if !slices.Equal(received, refs) {
			t.Error("retry lost its target")
		}
		close(entered)
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	a.deps.relayRecovery = func() (relaysetup.Recovery, error) {
		return relaysetup.Recovery{Relays: []relaysetup.RelayRecovery{{
			RelayURL: relay, Revocations: refs,
			Installation: &relaysetup.InstallationOffer{Options: relaysetup.CanResume, Attempt: "claim"},
		}}}, nil
	}
	server, err := listen(a, "token")
	if err != nil {
		t.Fatal(err)
	}
	defer server.close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws://"+server.address+"/control", &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer token"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.CloseNow() }()
	read := func() Message {
		t.Helper()
		var reply Message
		if err := wsjson.Read(ctx, conn, &reply); err != nil || reply.Error != nil {
			t.Fatalf("unexpected control response: %v %v", err, reply.Error)
		}
		return reply
	}
	initial := read()
	if initial.Snapshot == nil || initial.RelayRecovery != nil {
		t.Fatal("startup published recovery")
	}
	if err := wsjson.Write(ctx, conn, Request{ID: "1", Command: "retry_relay_revocations", Revocations: refs}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err := wsjson.Write(ctx, conn, Request{ID: "2", Command: "relay_recovery"}); err != nil {
		t.Fatal(err)
	}
	reply := read()
	if reply.ID != "2" || reply.Snapshot != nil || reply.RelayRecovery == nil || len(reply.RelayRecovery.Relays) != 1 {
		t.Fatal("recovery failed to return independently")
	}
	item := reply.RelayRecovery.Relays[0]
	if item.Installation == nil || item.Installation.Options != relaysetup.CanResume || !slices.Equal(item.Revocations, refs) {
		t.Fatal("pending installation and revocation must coexist")
	}
	close(release)
	if reply := read(); reply.ID != "1" || reply.Snapshot != nil || a.snapshot().Revision != initial.Snapshot.Revision {
		t.Fatal("revocation retry touched the foreground workflow")
	}
}
