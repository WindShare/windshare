package engine

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"testing"
	"testing/synctest"

	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/nodedirectory"
	"github.com/windshare/windshare/engine/internal/task"
	"github.com/windshare/windshare/engine/networkconfig"
	"github.com/windshare/windshare/engine/networkdirectory"
)

func TestNetworkActivitySpansPlanningAndConcurrentWorkflows(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stream, err := diagnostics.NewStream(64, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { stream.Close() })
		release := make(chan struct{})
		app := newTestEngine(t, Config{
			Diagnostics: stream.Sink(),
			Network: &networkconfig.Config{Directory: networkdirectory.Config{
				Network: "test", RefreshMode: networkdirectory.RefreshManual,
				Roots: []nodedirectory.Root{{ID: "test"}}, Mirrors: []string{"https://mirror.example/network"},
				Fetch: func(req *http.Request) ([]byte, error) {
					select {
					case <-release:
						return nil, errors.New("offline")
					case <-req.Context().Done():
						return nil, req.Context().Err()
					}
				},
			}},
		})
		checkTransitions := func(want ...bool) {
			t.Helper()
			synctest.Wait()
			var got []bool
			for len(stream.Records()) != 0 {
				event := <-stream.Records()
				if event.Name() == "network_activity_changed" && event.Scope().EngineID == app.identity {
					got = append(got, event.Payload().Get("active").Bool())
				}
			}
			if !slices.Equal(got, want) {
				t.Fatalf("activity transitions = %v, want %v", got, want)
			}
		}
		startTask := func() *Task[int] {
			t.Helper()
			current, err := start(app, t.Context(), func(ctx context.Context, _ task.Control) task.Completion[int] {
				<-ctx.Done()
				return task.Completion[int]{Outcome: task.OutcomeCancelled}
			})
			if err != nil {
				t.Fatal(err)
			}
			return current
		}
		finish := func(current *Task[int]) {
			current.Cancel()
			<-current.Done()
		}

		planned := make(chan error, 1)
		go func() {
			_, err := app.StartShare(t.Context(), ShareRequest{})
			planned <- err
		}()
		checkTransitions(true)
		finish(startTask())
		checkTransitions()
		first, second := startTask(), startTask()
		close(release)
		if err := <-planned; err == nil {
			t.Fatal("offline planning unexpectedly succeeded")
		}
		app.setTaskRefreshDemand(first.ID(), false)
		app.setTaskRefreshDemand(first.ID(), false)
		checkTransitions()
		finish(second)
		checkTransitions(false)
		app.setTaskRefreshDemand(second.ID(), true)
		checkTransitions()
		app.setTaskRefreshDemand(first.ID(), true)
		checkTransitions(true)
		other := startTask()
		app.setTaskRefreshDemand(first.ID(), false)
		finish(first)
		checkTransitions()
		finish(other)
		checkTransitions(false)
	})
}
