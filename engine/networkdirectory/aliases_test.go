package networkdirectory

import (
	"context"
	"errors"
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
		go func() { early <- d.RefreshAliases(t.Context(), []string{"jp1"}, nil) }()
		go func() { late <- d.RefreshAliases(t.Context(), []string{"new"}, nil) }()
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
		if err := d.RefreshAliases(t.Context(), aliases, nil); err != nil {
			t.Fatal(err)
		}
		lookup := d.LookupAliases(aliases)
		if lookup.RetryAfter != time.Second || lookup.Failure != nil || calls != MirrorsPerRefresh {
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
			if err := d.RefreshAliases(t.Context(), aliases, nil); err != nil {
				t.Fatal(err)
			}
			if n := calls.Load(); n != want {
				t.Fatalf("mirror calls=%d want %d", n, want)
			}
		}
		canceled, cancel := context.WithCancel(t.Context())
		cancel()
		if err := d.RefreshAliases(canceled, aliases, nil); err != context.Canceled || calls.Load() != 0 {
			t.Fatalf("canceled lookup started work: calls=%d err=%v", calls.Load(), err)
		}
		refresh(2)
		refresh(2)
		lookup := d.LookupAliases(aliases)
		if lookup.Refresh != nil || lookup.RetryAfter != MinimumBackoff || lookup.Changed == nil || lookup.Failure != nil || !d.RetryAt().IsZero() {
			t.Fatalf("missing alias affected directory availability: %+v", lookup)
		}
		if d.LookupAliases([]string{"other"}).Refresh == nil {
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
		if d.LookupAliases(aliases).Refresh == nil {
			t.Fatal("new cursor retained negative cache")
		}
	})
}

func TestIncompleteAliasSearchRetriesIndependentlyAndUsesNewSnapshot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := signing()
		stale, fresh := f.aliasUpdate(t, "new")
		started := time.Now()
		cfg := f.config()
		cfg.Now = func() time.Time { return f.now.Add(time.Since(started)) }
		cfg.Mirrors = []string{"https://one.example", "https://two.example"}
		var calls int
		release := make(chan struct{})
		cfg.Fetch = func(req *http.Request) ([]byte, error) {
			calls++
			if calls == 3 {
				<-release
			}
			if req.URL.Host == "two.example" {
				return nil, errors.New("offline")
			}
			if time.Since(started) >= time.Second {
				return fresh, nil
			}
			return stale, nil
		}
		d, err := New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer d.Close()
		synctest.Wait()
		calls = 0

		refresh := func(want int, aliases ...string) {
			t.Helper()
			if err := d.RefreshAliases(t.Context(), aliases, nil); err != nil || calls != want {
				t.Fatalf("refresh %v: calls=%d want=%d err=%v", aliases, calls, want, err)
			}
		}
		refresh(2, "new")
		refresh(2, "jp1", "new")
		lookup := d.LookupAliases([]string{"jp1", "new"})
		if _, ok := lookup.Snapshot.Resolve("jp1"); !ok || lookup.RetryAfter != time.Second || lookup.Failure != nil {
			t.Fatalf("partial alias result: %+v", lookup)
		}
		time.Sleep(time.Second / 2)
		other := make(chan error, 1)
		go func() { other <- d.RefreshAliases(t.Context(), []string{"new", "other"}, nil) }()
		synctest.Wait()
		during := d.LookupAliases([]string{"new"})
		close(release)
		if err := <-other; err != nil || calls != 4 || during.RetryAfter != time.Second/2 {
			t.Fatalf("concurrent pass masked retry: calls=%d delay=%v err=%v", calls, during.RetryAfter, err)
		}
		refresh(4, "new")
		if got := d.LookupAliases([]string{"new", "other"}).RetryAfter; got != time.Second/2 {
			t.Fatalf("unrelated lookup moved the first deadline: %s", got)
		}
		if err := d.Refresh(t.Context()); err != nil || calls != 5 {
			t.Fatalf("explicit maintenance deferred: calls=%d err=%v", calls, err)
		}
		time.Sleep(time.Second / 2)
		refresh(6, "new")
		if _, ok := d.LookupAliases([]string{"new"}).Snapshot.Resolve("new"); !ok {
			t.Fatal("updated mirror did not resolve the new alias on the first retry")
		}
		if d.LookupAliases([]string{"other"}).Refresh == nil {
			t.Fatal("new snapshot retained a partial search deadline")
		}
	})
}

func TestDeferredAliasJoinsMaintenanceWithoutExtendingItsDeadline(t *testing.T) {
	for _, tc := range []struct {
		name      string
		latency   time.Duration
		wantReads int
	}{
		{"still cooling", time.Second / 2, 1},
		{"deadline during maintenance", time.Second, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := signing()
				old, fresh := f.aliasUpdate(t, "new")
				start := time.Now()
				cfg := f.config()
				cfg.Now = func() time.Time { return f.now.Add(time.Since(start)) }
				cfg.Mirrors = []string{"https://one.example", "https://two.example"}
				maintenance := false
				reads := 0
				cfg.Fetch = func(req *http.Request) ([]byte, error) {
					if !maintenance {
						if req.URL.Host == "two.example" {
							return nil, errors.New("offline")
						}
						return old, nil
					}
					reads++
					if req.URL.Host == "one.example" {
						time.Sleep(tc.latency)
						return old, nil
					}
					return fresh, nil
				}
				d, err := New(cfg)
				if err != nil {
					t.Fatal(err)
				}
				defer d.Close()
				synctest.Wait()
				aliases := []string{"new"}
				if err := d.RefreshAliases(t.Context(), aliases, nil); err != nil {
					t.Fatal(err)
				}

				// An unchanged revision leaves the deadline as the only reason to continue.
				maintenance = true
				done := make(chan error, 1)
				go func() { done <- d.Refresh(t.Context()) }()
				synctest.Wait()
				if err := d.RefreshAliases(t.Context(), aliases, nil); err != nil {
					t.Fatal(err)
				}
				if err := <-done; err != nil {
					t.Fatal(err)
				}
				lookup := d.LookupAliases(aliases)
				_, found := lookup.Snapshot.Resolve("new")
				if reads != tc.wantReads || found != (tc.latency >= time.Second) || lookup.RetryAfter != time.Second-tc.latency {
					t.Fatalf("reads=%d resolved=%v retry=%v", reads, found, lookup.RetryAfter)
				}
			})
		})
	}
}

func TestAliasRetryResetsWhenMirrorCoverageChanges(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := signing()
		data := f.envelope(t, 1, 1, 0)
		started := time.Now()
		cfg := f.config()
		cfg.Now = func() time.Time { return f.now.Add(time.Since(started)) }
		cfg.Mirrors = []string{"https://one.example", "https://two.example"}
		online := false
		cfg.Fetch = func(req *http.Request) ([]byte, error) {
			if req.URL.Host == "two.example" && !online {
				return nil, errors.New("offline")
			}
			return data, nil
		}
		d, err := New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer d.Close()
		synctest.Wait()
		aliases := []string{"unknown"}
		check := func(want time.Duration) {
			t.Helper()
			if err := d.RefreshAliases(t.Context(), aliases, nil); err != nil {
				t.Fatal(err)
			}
			lookup := d.LookupAliases(aliases)
			if lookup.RetryAfter != want || lookup.Failure != nil || !d.RetryAt().IsZero() {
				t.Fatalf("online=%v: retry=%v want=%v failure=%v global=%v", online, lookup.RetryAfter, want, lookup.Failure, d.RetryAt())
			}
		}
		check(time.Second)
		time.Sleep(time.Second)
		online = true
		check(MinimumBackoff)
		time.Sleep(MinimumBackoff)
		online = false
		check(time.Second)
		d.NetworkChanged()
		if d.LookupAliases(aliases).Refresh == nil {
			t.Fatal("network change retained an incomplete search deadline")
		}
		check(time.Second)
	})
}

func TestIncompleteSearchBackoffIsBoundedAndForgetsIdleAttempts(t *testing.T) {
	now := time.Now()
	var retry aliasRetry
	for _, want := range []time.Duration{time.Second, 4 * time.Second, 16 * time.Second, MinimumBackoff, MinimumBackoff} {
		retry = retry.next(aliasSearchIncomplete, now)
		if got := retry.until.Sub(now); got != want {
			t.Fatalf("retry delay = %v, want %v", got, want)
		}
		now = retry.until
	}
	if got := retry.next(aliasSearchIncomplete, now.Add(time.Minute)); got.delay != time.Second {
		t.Fatalf("new attempt inherited stale delay: %v", got.delay)
	}
}

func TestSharedAliasDemandEndsPerJoin(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		firstFails, otherWaiting bool
		wantReads                int
	}{
		{"usable snapshot after join", false, false, 1},
		{"failed read after join", true, false, 1},
		{"same alias needed by another join", false, true, 2},
		{"failed read still has a waiter", true, true, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := signing()
				old, fresh := f.aliasUpdate(t, "new")
				cfg := f.config()
				cfg.Mirrors = []string{"https://one.example", "https://two.example"}
				release := make(chan struct{})
				calls := 0
				cfg.Fetch = func(req *http.Request) ([]byte, error) {
					calls++
					if calls == 1 {
						return old, nil
					}
					if calls == 2 {
						select {
						case <-release:
						case <-req.Context().Done():
							return nil, req.Context().Err()
						}
						if tc.firstFails {
							return nil, errors.New("offline")
						}
						return old, nil
					}
					return fresh, nil
				}
				d, err := New(cfg)
				if err != nil {
					t.Fatal(err)
				}
				defer d.Close()
				synctest.Wait()
				aliases := []string{"new"}
				joined := make(chan struct{})
				result := make(chan error, 2)
				go func() { result <- d.RefreshAliases(t.Context(), aliases, joined) }()
				if tc.otherWaiting {
					go func() { result <- d.RefreshAliases(t.Context(), aliases, nil) }()
				}
				synctest.Wait()
				close(joined)
				close(release)
				synctest.Wait()
				if err := <-result; err != nil {
					t.Fatal(err)
				}
				if tc.otherWaiting {
					if err := <-result; err != nil {
						t.Fatal(err)
					}
				}
				lookup := d.LookupAliases(aliases)
				_, found := lookup.Snapshot.Resolve("new")
				if calls-1 != tc.wantReads || found != tc.otherWaiting || lookup.RetryAfter != 0 || lookup.Failure != nil {
					t.Fatalf("reads=%d found=%v delay=%v failure=%v", calls-1, found, lookup.RetryAfter, lookup.Failure)
				}
			})
		})
	}
}
