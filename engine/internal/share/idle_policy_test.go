package share

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/connectivity/relayplan"
	"github.com/windshare/windshare/core/liveshare"
	"github.com/windshare/windshare/core/serviceauthority"
	"github.com/windshare/windshare/core/session/sendersession"
	"github.com/windshare/windshare/engine/internal/task"
)

func TestIdlePolicyUsesOnlyPublishedCandidates(t *testing.T) {
	network := []relayplan.Candidate{{URL: "official", Source: relayplan.Official}, {URL: "community", Source: relayplan.Community}}
	for _, tc := range []struct {
		frozen   []string
		identity serviceauthority.ShareAttribution
		want     IdleStatus
	}{
		{[]string{"own"}, 0, IdleStatus{Timeout: 96 * time.Hour}},
		{[]string{"own", "community"}, serviceauthority.ShareAttributionAccount, IdleStatus{Timeout: 6 * time.Hour}},
		{[]string{"community", "official"}, serviceauthority.ShareAttributionAnonymous, IdleStatus{Timeout: 2 * time.Hour}},
		{[]string{"own", "official"}, serviceauthority.ShareAttributionAccount, IdleStatus{Timeout: 6 * time.Hour, CanExtend: true}},
	} {
		got, _ := DesktopIdlePolicy().freeze(network, tc.frozen, func() (serviceauthority.ShareAttribution, <-chan struct{}) { return tc.identity, nil })
		if got != tc.want {
			t.Errorf("frozen %v = %+v, want %+v", tc.frozen, got, tc.want)
		}
	}
}

func TestIdleExpiryIndependentOfDiscoveryAndBlockedByActiveReads(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newShareFixture(t)
		ctx, cancel := context.WithCancelCause(t.Context())
		defer cancel(nil)
		f.dependencies.Control.Stop = func(reason task.StopReason) {
			if reason != task.ShareIdleExpired {
				t.Errorf("stop reason = %v", reason)
			}
			cancel(task.ErrShareIdleExpired)
		}
		var access sendersession.AccessActivity
		f.prepared.observeRuntime = func(c liveshare.RuntimeFactoryConfig) { access = c.AccessActivity }
		f.relays.wait = func(context.Context) error { time.Sleep(2 * time.Hour); return nil }
		done := fixtureRun(f, ctx, Request{IdlePolicy: IdlePolicy{configured: time.Hour}})
		if _, err := f.dependencies.Controller.Ready(ctx); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Hour - time.Second)
		if !access.BeginRequest() || !access.BeginRequest() {
			t.Fatal("early expiry")
		}
		access.EndRequest()
		time.Sleep(4 * time.Hour)
		access.EndRequest()
		time.Sleep(time.Hour - time.Second)
		if !access.BeginRequest() {
			t.Fatal("in-flight read lost protection")
		}
		access.EndRootPreload(false)
		time.Sleep(time.Second)
		synctest.Wait()
		if ctx.Err() == nil || access.BeginRequest() {
			t.Fatal("failed preload renewed the share")
		}
		if got := awaitResult(t, done); got.Outcome != task.OutcomeStopped || !got.Value.Ready {
			t.Fatalf("idle shutdown = %+v", got)
		}
	})
}

func TestAccountOverrideCannotReviveExpiredPendingShare(t *testing.T) {
	for _, elapsed := range []time.Duration{5 * time.Hour, 6 * time.Hour} {
		now := time.Now()
		resolved := make(chan struct{})
		var stopped bool
		d := Dependencies{Control: task.Control{
			Now:  func() time.Time { return now },
			Stop: func(reason task.StopReason) { stopped = reason == task.ShareIdleExpired },
		}}
		policy, err := RequestedIdlePolicy(72*time.Hour, true)
		if err != nil {
			t.Fatal(err)
		}
		identity := serviceauthority.ShareAttributionPending
		req := Request{IdlePolicy: policy, Network: []relayplan.Candidate{{Source: relayplan.Official, URL: "official"}},
			Attribution: func() (serviceauthority.ShareAttribution, <-chan struct{}) { return identity, resolved }}
		c := NewController()
		c.activity.publish(t.Context(), d, req, []string{"official"})
		now = now.Add(elapsed)
		identity = serviceauthority.ShareAttributionAccount
		close(resolved)
		wantActive := elapsed < 6*time.Hour
		if c.activity.allowRecovery() != wantActive || stopped == wantActive || (wantActive && c.IdleStatus().Timeout != 72*time.Hour) {
			t.Fatalf("after %v, stopped=%t, status=%+v", elapsed, stopped, c.IdleStatus())
		}
		c.activity.stop()
	}
}

func TestAttributionAndExtensionKeepOriginalAccessTime(t *testing.T) {
	for _, identity := range []serviceauthority.ShareAttribution{serviceauthority.ShareAttributionAccount, serviceauthority.ShareAttributionAnonymous} {
		synctest.Test(t, func(t *testing.T) {
			c := NewController()
			a := &c.activity
			resolved := make(chan struct{})
			var reason task.StopReason
			d := Dependencies{Control: task.Control{Now: time.Now, Stop: func(r task.StopReason) { reason = r }}}
			req := Request{Network: []relayplan.Candidate{{Source: relayplan.Official, URL: "official"}}, Attribution: func() (serviceauthority.ShareAttribution, <-chan struct{}) {
				select {
				case <-resolved:
					return identity, nil
				default:
					return serviceauthority.ShareAttributionPending, resolved
				}
			}}
			a.publish(t.Context(), d, req, []string{"official", "own"})
			defer a.stop()
			if c.IdleStatus() != (IdleStatus{Timeout: 6 * time.Hour}) || c.ExtendIdleTimeout(24*time.Hour) == nil {
				t.Fatal("pending policy")
			}
			time.Sleep(3 * time.Hour)
			close(resolved)
			if identity == serviceauthority.ShareAttributionAccount {
				if err := c.ExtendIdleTimeout(24 * time.Hour); err != nil {
					t.Fatal(err)
				}
				time.Sleep(20 * time.Hour)
				if !a.allowRecovery() {
					t.Fatal("expired before extended deadline")
				}
				time.Sleep(time.Hour)
				if c.ExtendIdleTimeout(72*time.Hour) == nil {
					t.Fatal("extended after expiry")
				}
			}
			if a.BeginRequest() || a.allowRecovery() || reason != task.ShareIdleExpired {
				t.Fatalf("late admission for %v, reason %v", identity, reason)
			}
		})
	}
}
