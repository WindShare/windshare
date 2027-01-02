package desktop

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/relayconfig"
	"github.com/windshare/windshare/host/desktop/internal/pickup"
)

const (
	testPickupDigits = "042193605"
	officialEntry    = "https://front.example"
	customEntry      = "https://custom.example/mount"
)

func pickupCommand(id string, entry pickup.Entry) Request {
	return Request{ID: id, Command: "receive_open", Receive: &ReceiveInput{Pickup: &pickup.Claim{Code: testPickupDigits, Entry: entry}}}
}

func TestDesktopPickupSurvivesLostReplyAndFailedJoin(t *testing.T) {
	full, _, secret := testReceiveLinks(t)
	authority, err := engine.ResolveReceiveLink(engine.ReceiveLinkInput{URL: full})
	if err != nil {
		t.Fatal(err)
	}
	var pickups, joins atomic.Int32
	var leaked atomic.Bool
	check := func(value any) {
		data, err := json.Marshal(value)
		if err != nil || bytes.Contains(data, []byte(testPickupDigits)) || bytes.Contains(data, []byte(secret)) {
			leaked.Store(true)
		}
	}
	started := make(chan struct{})
	release := make(chan struct{})
	root := catalog.DirectoryID{1}
	app := receiveAccessApp(t, dependencies{
		log:             func(_ string, payload any) { check(payload) },
		defaultFrontend: officialEntry,
		load:            func() (relayconfig.Config, error) { return relayconfig.Config{FrontURL: customEntry}, nil },
		pickup: func(ctx context.Context, req engine.PickupRequest) error {
			if pickups.Add(1) != 1 {
				t.Error("repeated one-time pickup")
				return engine.ErrPickupRefused
			}
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
				return ctx.Err()
			}
			if req.Frontend != customEntry || req.Code.Digits() != testPickupDigits || !req.CanAccept() || !req.Accept(authority.Clone()) {
				t.Error("did not accept the configured pickup")
			}
			if req.CanAccept() || req.Accept(authority.Clone()) {
				t.Error("duplicate adoption")
			}
			return nil
		},
		openReceiveSession: func(_ context.Context, req engine.ReceiveSessionRequest) (receiveSessionHandle, error) {
			if !bytes.Equal(req.Capability.ReadSecret, authority.ReadSecret) || req.Capability.ShareID != authority.ShareID {
				t.Error("lost authority")
			}
			if joins.Add(1) == 1 {
				clear(req.Capability.ReadSecret)
				failed := newFakeReceiveSession(nil)
				failed.state.State = engine.ReceiveSessionFailed
				failed.state.Error = context.DeadlineExceeded
				return failed, nil
			}
			session := newFakeReceiveSession(map[catalog.DirectoryID]engine.ReceiveDirectoryPage{root: {DirectoryID: root}})
			session.markConnected(root)
			return session, nil
		},
	})
	req := pickupCommand("1", pickup.Configured)
	stage := submitStage(t, app, req)
	if stage.State != ReceiveSessionPickingUp || stage.ShareID != "" {
		t.Fatal("exposed a session before pickup")
	}
	<-started
	replay := submitStage(t, app, req)
	if replay.SessionID != stage.SessionID || replay.State != ReceiveSessionPickingUp {
		t.Fatal("replay superseded pending pickup")
	}
	close(release)
	app.work.Wait()
	failed := submitStage(t, app, req)
	check(failed)
	if failed.State != ReceiveSessionFailed || failed.ShareID != authority.ShareID {
		t.Fatal("lost adopted authority on first JOIN failure")
	}
	retry := Request{ID: "2", Command: "receive_retry_session", Receive: &ReceiveInput{SessionID: stage.SessionID}}
	submitStage(t, app, retry)
	snap := waitSnapshotCondition(t, app, func(s Snapshot) bool { return s.ReceiveSession != nil && s.ReceiveSession.RootLoaded })
	check(snap)
	if pickups.Load() != 1 || joins.Load() != 2 || leaked.Load() {
		t.Fatal("unexpected authentication, JOIN count, or credential in diagnostics/snapshot")
	}
}

func TestDesktopPickupCannotReviveAbandonedIntent(t *testing.T) {
	full, _, _ := testReceiveLinks(t)
	authority, err := engine.ResolveReceiveLink(engine.ReceiveLinkInput{URL: full})
	if err != nil {
		t.Fatal(err)
	}
	for _, replace := range []bool{false, true} {
		t.Run(fmt.Sprintf("replace=%t", replace), func(t *testing.T) {
			started := make(chan struct{})
			var joins atomic.Int32
			app := receiveAccessApp(t, dependencies{
				defaultFrontend: officialEntry,
				pickup: func(ctx context.Context, req engine.PickupRequest) error {
					close(started)
					<-ctx.Done()
					if req.CanAccept() || req.Accept(authority.Clone()) {
						t.Error("abandoned pickup accepted")
					}
					return engine.ErrPickupUncertain
				},
				openReceiveSession: func(context.Context, engine.ReceiveSessionRequest) (receiveSessionHandle, error) {
					joins.Add(1)
					return newFakeReceiveSession(nil), nil
				},
			})
			req := pickupCommand("1", pickup.Official)
			submitStage(t, app, req)
			<-started
			next := Request{ID: "2", Command: "receive_close_session"}
			if replace {
				next = Request{ID: "2", Command: "receive_open", Receive: &ReceiveInput{URL: full}}
			}
			stage := submitStage(t, app, next)
			app.work.Wait()
			current := submitStage(t, app, req)
			if replace {
				if current == nil || current.SessionID != stage.SessionID || current.State != ReceiveSessionConnecting || joins.Load() != 1 {
					t.Fatal("late pickup replaced link")
				}
			} else if current != nil || joins.Load() != 0 {
				t.Fatal("late pickup reopened browser")
			}
		})
	}
}

func TestDesktopPickupFailuresNeverRetryOrFallBackAutomatically(t *testing.T) {
	for _, test := range []struct {
		failure error
		code    string
	}{
		{engine.ErrPickupRefused, "pickup_refused"}, {engine.ErrPickupUncertain, "pickup_uncertain"},
		{engine.ErrPairingBusy, "pickup_busy"}, {engine.ErrPairingService, "pickup_unsupported"},
		{engine.ErrPairingUnavailable, "pickup_unavailable"},
	} {
		t.Run(test.code, func(t *testing.T) {
			var calls atomic.Int32
			app := receiveAccessApp(t, dependencies{
				defaultFrontend: officialEntry,
				load:            func() (relayconfig.Config, error) { return relayconfig.Config{FrontURL: customEntry}, nil },
				pickup: func(_ context.Context, req engine.PickupRequest) error {
					n := calls.Add(1)
					if n == 1 && req.Frontend != customEntry || n == 2 && req.Frontend != officialEntry {
						t.Error("wrong pickup site")
					}
					return fmt.Errorf("%s: %w", testPickupDigits, test.failure)
				},
				openReceiveSession: func(context.Context, engine.ReceiveSessionRequest) (receiveSessionHandle, error) {
					t.Error("unauthorized JOIN")
					return nil, errors.New("unexpected JOIN")
				},
			})
			req := pickupCommand("1", pickup.Configured)
			submitStage(t, app, req)
			app.work.Wait()
			stage := submitStage(t, app, req)
			if stage.State != ReceiveSessionPickupFailed || stage.Error == nil || stage.Error.Code != test.code || stage.Error.Message != "" || calls.Load() != 1 {
				t.Fatal("missing sanitized pickup failure")
			}
			if reply := app.execute(Request{ID: "2", Command: "receive_retry_session", Receive: &ReceiveInput{SessionID: stage.SessionID}}); reply.Error == nil {
				t.Fatal("retry without authority")
			}
			submitStage(t, app, pickupCommand("3", pickup.Official))
			app.work.Wait()
			if calls.Load() != 2 {
				t.Fatal("explicit site selection unavailable")
			}
		})
	}
}

func TestOnlyExplicitValidPickupUsesSavedFrontend(t *testing.T) {
	full, base, key := testReceiveLinks(t)
	var loads atomic.Int32
	app := receiveAccessApp(t, dependencies{
		defaultFrontend: officialEntry,
		load: func() (relayconfig.Config, error) {
			loads.Add(1)
			return relayconfig.Config{}, errors.New("unreadable settings")
		},
		pickup: func(context.Context, engine.PickupRequest) error {
			t.Error("unexpected pickup request")
			return engine.ErrPickupRefused
		},
		openReceiveSession: func(context.Context, engine.ReceiveSessionRequest) (receiveSessionHandle, error) {
			return newFakeReceiveSession(nil), nil
		},
	})
	submitStage(t, app, Request{ID: "1", Command: "receive_open", Receive: &ReceiveInput{URL: full}})
	submitStage(t, app, Request{ID: "2", Command: "receive_open", Receive: &ReceiveInput{URL: base}})
	submitStage(t, app, Request{ID: "3", Command: "receive_open", Receive: &ReceiveInput{SeparateKey: key}})
	invalid := pickupCommand("4", pickup.Configured)
	invalid.Receive.Pickup.Code = "not a code " + testPickupDigits
	if got := app.execute(invalid); got.Error == nil || got.Error.Code != "invalid_pickup_code" {
		t.Fatal("accepted mixed text")
	}
	if loads.Load() != 0 {
		t.Fatal("ordinary link or invalid input loaded pickup settings")
	}
	submitStage(t, app, pickupCommand("5", pickup.Configured))
	app.work.Wait()
	if got := app.snapshot().ReceiveSession; got.State != ReceiveSessionPickupFailed || loads.Load() != 1 {
		t.Fatal("settings failure was ignored")
	}
}
