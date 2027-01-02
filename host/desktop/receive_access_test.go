package desktop

import (
	"bytes"
	"context"
	"sync/atomic"
	"testing"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/engine"
)

func receiveAccessApp(t *testing.T, deps dependencies) *Application {
	t.Helper()
	if deps.log == nil {
		deps.log = func(string, any) {}
	}
	deps.close = func(context.Context) error { return nil }
	app := newApplication("receive-access", deps)
	t.Cleanup(func() { _ = app.close() })
	return app
}

func submitStage(t *testing.T, app *Application, req Request) *ReceiveSessionView {
	t.Helper()
	reply := app.execute(req)
	if reply.Error != nil || reply.Snapshot == nil {
		t.Fatalf("stage command %s failed: %+v", req.Command, reply.Error)
	}
	return reply.Snapshot.ReceiveSession
}

func TestReceiveStageReplayAndRetryUseCurrentAuthority(t *testing.T) {
	full, _, _ := testReceiveLinks(t)
	want, err := engine.ResolveReceiveLink(engine.ReceiveLinkInput{URL: full})
	if err != nil {
		t.Fatal(err)
	}
	var attempts atomic.Int32
	app := receiveAccessApp(t, dependencies{
		openReceiveSession: func(_ context.Context, req engine.ReceiveSessionRequest) (receiveSessionHandle, error) {
			if req.Connectivity != engine.ConnectivityRelayOnly || !bytes.Equal(req.Capability.ReadSecret, want.ReadSecret) || req.Capability.ShareID != want.ShareID {
				t.Error("JOIN lost the link authority or connectivity selection")
			}
			clear(req.Capability.ReadSecret)
			if attempts.Add(1) == 1 {
				return nil, context.DeadlineExceeded
			}
			session := newFakeReceiveSession(nil)
			session.markConnected(catalog.DirectoryID{})
			return session, nil
		},
	})
	open := Request{ID: "1", Command: "receive_open", Receive: &ReceiveInput{URL: full, Connectivity: "relay-only"}}
	first := submitStage(t, app, open)
	app.work.Wait()
	if got := submitStage(t, app, open); got.SessionID != first.SessionID || got.State != ReceiveSessionFailed {
		t.Fatal("replay started a new JOIN")
	}
	conflict := open
	conflict.Receive = &ReceiveInput{URL: "other"}
	if reply := app.execute(conflict); reply.Error == nil || reply.Error.Code != "request_id_conflict" {
		t.Fatal("conflicting replay accepted")
	}
	retry := Request{ID: "2", Command: "receive_retry_session", Receive: &ReceiveInput{SessionID: first.SessionID}}
	second := submitStage(t, app, retry)
	app.work.Wait()
	if got := submitStage(t, app, retry); got.SessionID == first.SessionID || got.SessionID != second.SessionID || got.State != ReceiveSessionConnected || attempts.Load() != 2 {
		t.Fatal("retry did not converge on one new attempt")
	}
	stale := retry
	stale.ID = "3"
	if reply := app.execute(stale); reply.Error == nil {
		t.Fatal("accepted stale retry")
	}
	app.mu.Lock()
	_, download, _, sourceErr := app.resolveDownloadSourceLocked(&ReceiveInput{SessionID: second.SessionID})
	retained := app.receiveStage.capability.ReadSecret
	app.mu.Unlock()
	if sourceErr != nil {
		t.Fatal(sourceErr)
	}
	closeReq := Request{ID: "4", Command: "receive_close_session"}
	submitStage(t, app, closeReq)
	if !bytes.Equal(retained, make([]byte, len(retained))) || !bytes.Equal(download.ReadSecret, want.ReadSecret) {
		t.Fatal("browser and transfer must release secrets independently")
	}
	if submitStage(t, app, open) != nil || submitStage(t, app, retry) != nil {
		t.Fatal("replay resurrected closed access")
	}
	open.ID = "5"
	next := submitStage(t, app, open)
	if got := submitStage(t, app, closeReq); got == nil || got.SessionID != next.SessionID {
		t.Fatal("replayed close detached a newer access")
	}
}

func TestReceiveCloseRejectsLateJoin(t *testing.T) {
	full, _, _ := testReceiveLinks(t)
	late := newFakeReceiveSession(nil)
	started := make(chan struct{})
	app := receiveAccessApp(t, dependencies{
		openReceiveSession: func(ctx context.Context, _ engine.ReceiveSessionRequest) (receiveSessionHandle, error) {
			close(started)
			<-ctx.Done()
			return late, nil
		},
	})
	submitStage(t, app, Request{ID: "1", Command: "receive_open", Receive: &ReceiveInput{URL: full}})
	<-started
	submitStage(t, app, Request{ID: "2", Command: "receive_close_session"})
	app.work.Wait()
	if !late.closed.Load() || app.snapshot().ReceiveSession != nil {
		t.Fatal("late handle outlived the browser")
	}
}
