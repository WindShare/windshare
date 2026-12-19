package networkdirectory

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestAliasWaiterLeavesWhileOtherTargetsUseTheSamePass(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := signing()
		old, fresh := f.aliasUpdate(t, "new")
		config := f.config()
		config.Mirrors = []string{"https://one.example/directory", "https://two.example/directory"}
		first, second := make(chan struct{}), make(chan struct{})
		calls := 0
		config.Fetch = func(req *http.Request) ([]byte, error) {
			calls++
			if calls == 1 {
				<-first
				return old, nil
			}
			select {
			case <-second:
				return fresh, nil
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
		}
		d, err := New(config)
		if err != nil {
			t.Fatal(err)
		}
		defer d.Close()
		synctest.Wait()
		early, late := make(chan error, 1), make(chan error, 1)
		go func() { early <- d.RefreshAliases(t.Context(), []string{"jp1"}) }()
		go func() { late <- d.RefreshAliases(t.Context(), []string{"new"}) }()
		synctest.Wait()
		close(first)
		synctest.Wait()
		if len(early) != 1 || <-early != nil || len(late) != 0 || calls != 2 {
			t.Fatal("the first caller did not finish independently of the second read")
		}
		close(second)
		if err := <-late; err != nil || calls != 2 {
			t.Fatalf("second lookup: calls=%d err=%v", calls, err)
		}
	})
}

func TestUnvisitedLiveMirrorPreventsCachingAnAliasMiss(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := signing()
		old, fresh := f.aliasUpdate(t, "new")
		cfg := f.config()
		cfg.Mirrors = []string{"https://a.example", "https://b.example", "https://c.example", "https://d.example"}
		calls := 0
		cfg.Fetch = func(req *http.Request) ([]byte, error) {
			calls++
			if req.URL.Host == "d.example" {
				return fresh, nil
			}
			return old, nil
		}
		d, err := New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer d.Close()
		synctest.Wait()
		calls = 0
		aliases := []string{"new"}
		if err := d.RefreshAliases(t.Context(), aliases); err != nil {
			t.Fatal(err)
		}
		lookup := d.LookupAliases(aliases)
		if lookup.RetryAfter != 0 || lookup.Failure != nil || calls != MirrorsPerRefresh {
			t.Fatalf("budget exhaustion: calls=%d delay=%s failure=%v", calls, lookup.RetryAfter, lookup.Failure)
		}
	})
}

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
