package networkdirectory

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestMissingAliasCooldownIsSharedAndScoped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := signing()
		first, next := f.envelope(t, 1, 1, 0), f.envelope(t, 1, 2, 0)
		start := time.Now()
		cfg := f.config()
		cfg.Now = func() time.Time { return f.now.Add(time.Since(start)) }
		cfg.Mirrors = []string{"https://one.example/directory", "https://two.example/directory"}
		var calls atomic.Int32
		var advance atomic.Bool
		cfg.Fetch = func(*http.Request) ([]byte, error) {
			calls.Add(1)
			if advance.Load() {
				return next, nil
			}
			return first, nil
		}
		d, err := New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer d.Close()
		synctest.Wait()
		calls.Store(0)
		aliases := []string{"missing"}
		refresh := func(want int32) {
			t.Helper()
			if err := d.RefreshAliases(t.Context(), aliases); err != nil {
				t.Fatal(err)
			}
			if n := calls.Load(); n != want {
				t.Fatalf("mirror calls=%d want %d", n, want)
			}
		}
		canceled, cancel := context.WithCancel(t.Context())
		cancel()
		if err := d.RefreshAliases(canceled, aliases); err != context.Canceled || calls.Load() != 0 {
			t.Fatalf("canceled lookup started work: calls=%d err=%v", calls.Load(), err)
		}
		refresh(2)
		refresh(2)
		lookup := d.LookupAliases(aliases)
		if lookup.RetryAfter != MinimumBackoff || lookup.Changed == nil || lookup.Failure != nil || !d.RetryAt().IsZero() {
			t.Fatalf("missing alias affected directory availability: %+v", lookup)
		}
		if d.LookupAliases([]string{"other"}).RetryAfter != 0 {
			t.Fatal("unrelated alias was throttled")
		}
		time.Sleep(MinimumBackoff)
		refresh(4)
		refresh(4)
		if got := d.LookupAliases(aliases).RetryAfter; got != 2*MinimumBackoff {
			t.Fatalf("unchanged cursor retry delay = %s", got)
		}
		d.NetworkChanged()
		select {
		case <-lookup.Changed:
		default:
			t.Fatal("network change did not release waiters")
		}
		refresh(6)
		lookup = d.LookupAliases(aliases)
		advance.Store(true)
		if err := d.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		select {
		case <-lookup.Changed:
		default:
			t.Fatal("new directory did not release waiters")
		}
		if d.LookupAliases(aliases).RetryAfter != 0 {
			t.Fatal("new cursor retained negative cache")
		}
	})
}
