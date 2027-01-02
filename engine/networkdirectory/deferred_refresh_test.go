package networkdirectory

import (
	"net/http"
	"sync/atomic"
	"testing"
	"testing/synctest"
)

func TestDirectoryWaitsForRouteAndHonorsRefreshLimits(t *testing.T) {
	for _, tc := range []struct {
		name          string
		limit, demand RefreshMode
		wantCalls     int32
	}{
		{"alias", RefreshPeriodic, RefreshPeriodic, 1},
		{"fresh direct", RefreshPeriodic, RefreshWhenExpired, 0},
		{"relay only", RefreshPeriodic, RefreshManual, 0},
		{"narrowed upstream", RefreshWhenExpired, RefreshPeriodic, 0},
		{"disabled upstream", RefreshManual, RefreshPeriodic, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := signing()
				c := f.config()
				c.Embedded = f.envelope(t, 1, 1, 0)
				c.Mirrors = []string{"https://mirror.example/directory"}
				var calls atomic.Int32
				c.Fetch = func(*http.Request) ([]byte, error) {
					calls.Add(1)
					return c.Embedded, nil
				}
				ready := make(chan RefreshMode, 1)
				c.RefreshMode, c.RefreshAfter = tc.limit, ready
				d, err := New(c)
				if err != nil {
					t.Fatal(err)
				}
				defer d.Close()
				d.NetworkChanged()
				d.TriggerRefresh()
				synctest.Wait()
				if calls.Load() != 0 {
					t.Fatal("polled before receiving a route")
				}
				ready <- tc.demand
				close(ready)
				synctest.Wait()
				if calls.Load() != tc.wantCalls {
					t.Fatalf("mirror calls = %d", calls.Load())
				}
			})
		})
	}
}

func TestAbandonedRefreshDoesNotBlockClose(t *testing.T) {
	for _, abandon := range []bool{false, true} {
		c := signing().config()
		c.Mirrors = []string{"https://mirror.example/directory"}
		ready := make(chan RefreshMode)
		c.RefreshAfter = ready
		c.Fetch = func(*http.Request) ([]byte, error) {
			t.Error("abandoned operation triggered a refresh")
			return nil, http.ErrServerClosed
		}
		d, err := New(c)
		if err != nil {
			t.Fatal(err)
		}
		if abandon {
			close(ready)
		}
		d.Close()
	}
}
