package share

import (
	"context"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/core/liveshare"
	"github.com/windshare/windshare/core/session/sendersession"
	"github.com/windshare/windshare/engine/internal/task"
)

func TestShareRefreshDemandTracksPublishedAccessAcrossSessions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newShareFixture(t)
		var access sendersession.AccessActivity
		f.prepared.observeRuntime = func(config liveshare.RuntimeFactoryConfig) { access = config.AccessActivity }
		f.relays.wait = func(context.Context) error {
			time.Sleep(4 * time.Hour)
			return nil
		}
		changes := make(chan bool, 8)
		f.dependencies.SetRefreshDemand = func(active bool) { changes <- active }
		check := func(want ...bool) {
			t.Helper()
			synctest.Wait()
			var got []bool
			for len(changes) != 0 {
				got = append(got, <-changes)
			}
			if !slices.Equal(got, want) {
				t.Fatalf("refresh demand changes = %v, want %v", got, want)
			}
		}
		ctx, stop := context.WithCancelCause(t.Context())
		defer stop(task.ErrShareStopped)
		done := fixtureRun(f, ctx, Request{})
		if _, err := f.dependencies.Controller.Ready(ctx); err != nil || access == nil {
			t.Fatalf("ready error = %v, access = %T", err, access)
		}
		time.Sleep(3*time.Hour - time.Nanosecond)
		check()
		time.Sleep(time.Nanosecond)
		check(false)
		time.Sleep(5 * 24 * time.Hour)
		check()
		select {
		case <-f.relays.stopped:
			t.Fatal("idle share stopped relay recovery")
		default:
		}

		access.RootPreloaded()
		check(true)
		time.Sleep(2 * time.Hour)
		access.RootPreloaded()
		time.Sleep(time.Hour)
		check()
		access.BeginRequest()
		access.BeginRequest()
		access.EndRequest()
		time.Sleep(4 * time.Hour)
		check()
		access.EndRequest()
		time.Sleep(3*time.Hour - time.Nanosecond)
		check()
		time.Sleep(time.Nanosecond)
		check(false)
		access.BeginRequest()
		check(true)
		access.EndRequest()
		time.Sleep(3 * time.Hour)
		check(false)

		stop(task.ErrShareStopped)
		result := awaitResult(t, done)
		if result.Outcome != task.OutcomeStopped || !result.Value.Ready {
			t.Fatalf("manual stop after idle = %+v", result)
		}
		access.RootPreloaded()
		check()
	})
}

func TestShareActivityRechecksWallTimeAfterSleepAndRollback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var offset time.Duration
		var changes []bool
		a := &shareActivity{
			now:       func() time.Time { return time.Now().Add(offset) },
			setDemand: func(active bool) { changes = append(changes, active) },
		}
		tick := a.published()
		defer a.stop()
		offset = -24 * time.Hour
		<-tick
		a.checkIdle()
		offset += shareIdleThreshold - maxIdleCheckDelay - time.Second
		<-tick
		a.checkIdle()
		if len(changes) != 0 {
			t.Fatal("rollback shortened the idle window")
		}
		<-tick
		a.checkIdle()
		a.RootPreloaded()
		offset += 6 * time.Hour
		<-tick
		a.checkIdle()
		if !slices.Equal(changes, []bool{false, true, false}) {
			t.Fatalf("wall clock transitions = %v", changes)
		}
	})
}
