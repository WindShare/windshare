package networkdirectory

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"log/slog"
	"net/http"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/nodedirectory"
)

type signingFixture struct {
	root, online ed25519.PrivateKey
	roots        []nodedirectory.Root
	now          time.Time
}

func signing() signingFixture {
	root := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{3}, 32))
	online := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{4}, 32))
	return signingFixture{root: root, online: online, roots: []nodedirectory.Root{{ID: "root", Key: root.Public().(ed25519.PublicKey)}}, now: time.Date(2026, 11, 13, 0, 0, 0, 0, time.UTC)}
}
func (f signingFixture) envelope(t *testing.T, generation, serial uint64, age time.Duration) []byte {
	t.Helper()
	certificate, err := nodedirectory.Certify(nodedirectory.Certificate{Format: 1, Network: "fixture", Generation: generation,
		Key: base64.RawURLEncoding.EncodeToString(f.online.Public().(ed25519.PublicKey)), NotBefore: f.now.Add(-age - time.Hour), ExpiresAt: f.now.Add(30 * 24 * time.Hour)}, "root", f.root)
	if err != nil {
		t.Fatal(err)
	}
	payload := nodedirectory.Payload{Format: 1, Network: "fixture", Generation: generation, Serial: serial, IssuedAt: f.now.Add(-age), ExpiresAt: f.now.Add(-age + 24*time.Hour),
		Nodes: []nodedirectory.Node{{Alias: "jp1", NodeKey: base64.RawURLEncoding.EncodeToString(f.online.Public().(ed25519.PublicKey)), Relay: "https://jp1.example", Roles: []string{"relay"}, Zone: "global", Region: "jp", Provider: "provider", Operator: "operator", CapacityMbps: 50, Status: nodedirectory.Active}}}
	data, err := nodedirectory.Sign(payload, certificate, f.online, f.roots)
	if err != nil {
		t.Fatal(err)
	}
	return data
}
func (f signingFixture) config() Config {
	return Config{Network: "fixture", Roots: f.roots, Now: func() time.Time { return f.now }, Order: func(n int) []int {
		indices := make([]int, n)
		for i := range indices {
			indices[i] = i
		}
		return indices
	}}
}

func TestCancelledWaiterDoesNotCancelSharedRefresh(t *testing.T) {
	f := signing()
	config := f.config()
	data := f.envelope(t, 1, 1, 0)
	config.Mirrors = []string{"https://mirror.example/network"}
	entered, release := make(chan context.Context, 1), make(chan struct{})
	config.Fetch = func(req *http.Request) ([]byte, error) {
		ctx := req.Context()
		entered <- ctx
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-release:
			return data, nil
		}
	}
	directory, err := New(config)
	if err != nil {
		t.Fatal(err)
	}
	defer directory.Close()
	request := <-entered
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := directory.Refresh(cancelled); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if request.Err() != nil {
		t.Fatal("caller cancelled shared request")
	}
	directory.mu.Lock()
	done := directory.refreshing.done
	directory.mu.Unlock()
	close(release)
	<-done
	snapshot, usable := directory.Snapshot()
	if !usable || snapshot.Cursor().Serial != 1 {
		t.Fatal("refresh not installed")
	}
}

func TestExpiredReleaseSeedStillPreventsGenerationRollback(t *testing.T) {
	f := signing()
	config := f.config()
	config.Embedded = f.envelope(t, 2, 1, 10*24*time.Hour)
	config.Mirrors = []string{"https://mirror.example/network"}
	old := f.envelope(t, 1, 100, 0)
	config.Fetch = func(*http.Request) ([]byte, error) { return old, nil }
	directory, err := New(config)
	if err != nil {
		t.Fatal(err)
	}
	defer directory.Close()
	if err := directory.Refresh(context.Background()); !errors.Is(err, nodedirectory.ErrRollback) {
		t.Fatal(err)
	}
	snapshot, usable := directory.Snapshot()
	if usable || snapshot.Cursor().Generation != 2 {
		t.Fatal("expired trust resurrected")
	}
}

func TestMirrorFallbackBackoffAndAliasRefresh(t *testing.T) {
	f := signing()
	config := f.config()
	config.Embedded = f.envelope(t, 1, 1, 0)
	config.Mirrors = []string{"https://bad.example/network", "https://good.example/network"}
	data := f.envelope(t, 1, 2, 0)
	var calls atomic.Int32
	config.Fetch = func(req *http.Request) ([]byte, error) {
		address := req.URL.String()
		calls.Add(1)
		if address == config.Mirrors[0] {
			return []byte(`{}`), nil
		}
		return data, nil
	}
	directory, err := New(config)
	if err != nil {
		t.Fatal(err)
	}
	defer directory.Close()
	if err := directory.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	snapshot, usable := directory.Snapshot()
	if !usable || snapshot.Cursor().Serial != 2 {
		t.Fatal("mirror fallback lost verified snapshot")
	}
	// Success must not suppress an explicit unknown-alias refresh for six hours.
	previous := calls.Load()
	if err := directory.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if calls.Load() <= previous {
		t.Fatal("explicit refresh suppressed by periodic schedule")
	}
}

func TestFileCacheSerializesCompetingDirectoryUpdates(t *testing.T) {
	f := signing()
	path := filepath.Join(t.TempDir(), "config.json")
	cache := NewFileCache(path, f.config().Network)
	config := f.config()
	config.Cache = cache
	config.Embedded = f.envelope(t, 1, 10, 0)
	first, err := New(config)
	if err != nil {
		t.Fatal(err)
	}
	first.Close()
	config.Embedded = f.envelope(t, 1, 9, 0)
	second, err := New(config)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	snapshot, usable := second.Snapshot()
	if !usable || snapshot.Cursor().Serial != 10 {
		t.Fatal("disk rollback")
	}
	record, err := cache.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	other, err := NewFileCache(path, "other-network").Load(t.Context())
	if err != nil || len(other.Envelope) != 0 {
		t.Fatal("independent networks shared a trust history", err)
	}
	if record.Cursor.Serial != 10 || record.Aliases["jp1"] != "wss://jp1.example/v2/ws" {
		t.Fatal(record)
	}
}

func TestAutomaticRefreshCoalescesAndRetainsFailureBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := signing()
		config := f.config()
		data := f.envelope(t, 1, 1, 0)
		config.Embedded = data
		config.Mirrors = []string{"https://mirror.example/network"}
		start := time.Now()
		config.Now = func() time.Time { return f.now.Add(time.Since(start)) }
		var calls atomic.Int32
		var offline atomic.Bool
		config.Fetch = func(*http.Request) ([]byte, error) {
			calls.Add(1)
			if offline.Load() {
				return nil, errors.New("offline")
			}
			return data, nil
		}
		d, err := New(config)
		if err != nil {
			t.Fatal(err)
		}
		defer d.Close()
		synctest.Wait()
		trigger := func() {
			for range 10 {
				d.TriggerRefresh()
			}
			synctest.Wait()
		}
		expect := func(n int32) {
			t.Helper()
			synctest.Wait()
			if calls.Load() != n {
				t.Fatalf("refreshes = %d, want %d", calls.Load(), n)
			}
		}
		expect(1)
		trigger()
		time.Sleep(MinimumBackoff - time.Nanosecond)
		expect(1)
		time.Sleep(time.Nanosecond)
		expect(2)
		// An unknown alias can still require an immediate signed directory read.
		if err := d.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		expect(3)
		offline.Store(true)
		if err := d.Refresh(t.Context()); !errors.Is(err, ErrUnavailable) {
			t.Fatal(err)
		}
		expect(4)
		trigger()
		time.Sleep(MinimumBackoff)
		expect(5)
		trigger()
		time.Sleep(2*MinimumBackoff - time.Nanosecond)
		expect(5)
		offline.Store(false)
		time.Sleep(time.Nanosecond)
		expect(6)
	})
}

func TestCloseJoinsRefreshDuringConcurrentRequests(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		config := signing().config()
		config.Mirrors = []string{"https://mirror.example/network"}
		entered, release := make(chan struct{}), make(chan struct{})
		var calls atomic.Int32
		config.Fetch = func(req *http.Request) ([]byte, error) {
			ctx := req.Context()
			calls.Add(1)
			close(entered)
			<-ctx.Done()
			<-release
			return nil, ctx.Err()
		}
		d, err := New(config)
		if err != nil {
			t.Fatal(err)
		}
		<-entered
		var callers sync.WaitGroup
		for range 16 {
			callers.Go(func() { _ = d.Refresh(t.Context()) })
		}
		closed := make(chan struct{})
		go func() { d.Close(); close(closed) }()
		synctest.Wait()
		select {
		case <-closed:
			t.Fatal("Close returned before the fetch released its resources")
		default:
		}
		close(release)
		<-closed
		callers.Wait()
		if err := d.Refresh(t.Context()); !errors.Is(err, context.Canceled) || calls.Load() != 1 {
			t.Fatalf("post-close refresh=%v calls=%d", err, calls.Load())
		}
	})
}

func TestDirectoryRefreshEmitsStructuredDiagnosticsWithoutSlog(t *testing.T) {
	var slogOutput bytes.Buffer
	previousLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&slogOutput, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previousLogger) })

	stream, err := diagnostics.NewStream(32, nil)
	if err != nil {
		t.Fatal(err)
	}
	f := signing()
	config := f.config()
	config.Embedded = f.envelope(t, 1, 1, 0)
	config.Mirrors = []string{"https://bad.example/network", "https://good.example/network"}
	config.Diagnostics = stream.Sink().Bind(diagnostics.Scope{EngineID: "engine-dir"})
	valid := f.envelope(t, 1, 2, 0)
	var failAll atomic.Bool
	config.Fetch = func(req *http.Request) ([]byte, error) {
		mirror := req.URL.String()
		if failAll.Load() {
			return nil, errors.New("offline")
		}
		if mirror == config.Mirrors[0] {
			return []byte(`{}`), nil
		}
		return valid, nil
	}
	directory, err := New(config)
	if err != nil {
		t.Fatal(err)
	}
	if err := directory.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	failAll.Store(true)
	if err := directory.Refresh(t.Context()); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("expected failure, got %v", err)
	}
	if err := directory.Refresh(t.Context()); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("expected deferred backoff, got %v", err)
	}
	directory.Close()
	stream.Close()

	var sawVerifyFailure, sawAccepted, sawCompletedSuccess, sawFetchFailure, sawDeferred bool
	for record := range stream.Records() {
		if record.Scope() != (diagnostics.Scope{EngineID: "engine-dir"}) {
			t.Fatalf("unexpected scope: %+v", record.Scope())
		}
		payload := record.Payload()
		switch record.Name() {
		case "network_directory_refresh":
			switch payload.Get("stage").Text() {
			case "verify":
				if payload.Get("mirror").Text() == config.Mirrors[0] && payload.Get("error").Text() != "" && !payload.Get("trusted_until").Present() {
					sawVerifyFailure = true
				}
			case "accepted":
				if payload.Get("mirror").Text() == config.Mirrors[1] && payload.Get("tier").Text() == mirrorTierLive && payload.Get("serial").Uint() == 2 && payload.Get("trusted_until").Text() != "" {
					sawAccepted = true
				}
			case "fetch":
				if payload.Get("error").Text() == "offline" {
					sawFetchFailure = true
				}
			}
		case "network_directory_refresh_completed":
			if payload.Get("failures").Uint() == 0 && payload.Get("serial").Uint() == 2 && !payload.Get("error").Present() {
				sawCompletedSuccess = true
			}
		case "network_directory_refresh_deferred":
			if payload.Get("reason").Text() == string(SnapshotUnavailable) && payload.Get("retry_at").Text() != "" {
				sawDeferred = true
			}
		}
	}
	if !sawVerifyFailure || !sawAccepted || !sawCompletedSuccess || !sawFetchFailure || !sawDeferred {
		t.Fatalf("missing directory diagnostics: verify=%t accepted=%t completed=%t fetch=%t deferred=%t",
			sawVerifyFailure, sawAccepted, sawCompletedSuccess, sawFetchFailure, sawDeferred)
	}
	if slogOutput.Len() != 0 {
		t.Fatalf("directory bypassed diagnostics sink via slog: %s", slogOutput.String())
	}
}

func TestNewWithoutMirrorsDoesNotPollOrPoisonAvailability(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := signing()
		config := f.config()
		config.Embedded = f.envelope(t, 1, 1, 0)
		var calls atomic.Int32
		config.Fetch = func(*http.Request) ([]byte, error) {
			calls.Add(1)
			return nil, errors.New("unexpected fetch")
		}
		directory, err := New(config)
		if err != nil {
			t.Fatal(err)
		}
		defer directory.Close()
		synctest.Wait()
		if calls.Load() != 0 {
			t.Fatalf("background fetch calls = %d, want 0", calls.Load())
		}
		snapshot, usable := directory.Snapshot()
		if !usable || snapshot.Cursor().Serial != 1 {
			t.Fatalf("embedded snapshot unusable: usable=%t serial=%d", usable, snapshot.Cursor().Serial)
		}
		if failure := directory.Unavailability(); failure != nil {
			t.Fatalf("unexpected unavailability without mirrors: %+v", failure)
		}
		if retryAt := directory.RetryAt(); !retryAt.IsZero() {
			t.Fatalf("unexpected retry backoff without mirrors: %v", retryAt)
		}
		var unavailable *UnavailableError
		if err := directory.Refresh(context.Background()); !errors.As(err, &unavailable) || unavailable.Reason != Unprovisioned {
			t.Fatalf("explicit Refresh without mirrors err = %v, want Unprovisioned", err)
		}
		if retryAt := directory.RetryAt(); !retryAt.IsZero() {
			t.Fatalf("explicit Refresh without mirrors poisoned RetryAt: %v", retryAt)
		}
	})

	t.Run("unprovisioned roots with mirrors does not spin", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var calls atomic.Int32
			directory, err := New(Config{
				Network: "fixture",
				Mirrors: []string{"https://mirror.example/directory"},
				Fetch: func(*http.Request) ([]byte, error) {
					calls.Add(1)
					return nil, errors.New("unexpected fetch")
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer directory.Close()
			synctest.Wait()
			if calls.Load() != 0 || directory.BackgroundRefreshEnabled() {
				t.Fatalf("unprovisioned directory polled: calls=%d enabled=%t", calls.Load(), directory.BackgroundRefreshEnabled())
			}
		})
	})
}

func TestRefreshModesAndPersistedFreshness(t *testing.T) {
	t.Run("RefreshManual skips background polling while keeping mirrors usable", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := signing()
			stale := f.envelope(t, 1, 1, 0)
			fresh := f.envelope(t, 1, 2, 0)
			config := f.config()
			config.Embedded = stale
			config.Mirrors = []string{"https://mirror.example/directory"}
			config.RefreshMode = RefreshManual
			var calls atomic.Int32
			config.Fetch = func(*http.Request) ([]byte, error) {
				calls.Add(1)
				return fresh, nil
			}
			directory, err := New(config)
			if err != nil {
				t.Fatal(err)
			}
			defer directory.Close()
			synctest.Wait()
			if calls.Load() != 0 {
				t.Fatalf("RefreshManual background fetches = %d, want 0", calls.Load())
			}
			if directory.BackgroundRefreshEnabled() {
				t.Fatal("RefreshManual reported BackgroundRefreshEnabled=true")
			}
			lookup := directory.LookupAliases([]string{"missing"})
			if lookup.Failure != nil || lookup.Refresh == nil {
				t.Fatalf("RefreshManual poisoned LookupAliases: %+v", lookup)
			}
			if err := directory.Refresh(context.Background()); err != nil {
				t.Fatalf("explicit Refresh in RefreshManual failed: %v", err)
			}
			snapshot, usable := directory.Snapshot()
			if !usable || snapshot.Cursor().Serial != 2 || calls.Load() != 1 {
				t.Fatalf("after explicit Refresh: usable=%t serial=%d calls=%d", usable, snapshot.Cursor().Serial, calls.Load())
			}
		})
	})

	t.Run("RefreshWhenExpired stays silent while usable and refreshes at expiry", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := signing()
			initial := f.envelope(t, 1, 1, 0)
			start := time.Now()
			nowFn := func() time.Time { return f.now.Add(time.Since(start)) }
			var calls atomic.Int32
			config := f.config()
			config.Embedded = initial
			config.Mirrors = []string{"https://mirror.example/directory"}
			config.RefreshMode = RefreshWhenExpired
			config.Now = nowFn
			config.Fetch = func(*http.Request) ([]byte, error) {
				calls.Add(1)
				return f.envelope(t, 1, 2, -8*24*time.Hour), nil
			}
			directory, err := New(config)
			if err != nil {
				t.Fatal(err)
			}
			defer directory.Close()
			synctest.Wait()
			if calls.Load() != 0 {
				t.Fatalf("RefreshWhenExpired fetched while usable: calls=%d", calls.Load())
			}
			snapshot, usable := directory.Snapshot()
			if !usable {
				t.Fatal("embedded snapshot should be usable initially")
			}
			untilExpiry := snapshot.TrustedUntil(nodedirectory.DefaultGrace).Sub(nowFn())
			time.Sleep(untilExpiry - time.Second)
			synctest.Wait()
			if calls.Load() != 0 {
				t.Fatalf("RefreshWhenExpired fetched before expiry: calls=%d", calls.Load())
			}
			time.Sleep(time.Second)
			synctest.Wait()
			if calls.Load() != 1 {
				t.Fatalf("RefreshWhenExpired did not refresh at expiry: calls=%d", calls.Load())
			}
			updated, usable := directory.Snapshot()
			if !usable || updated.Cursor().Serial != 2 {
				t.Fatalf("post-expiry snapshot = (usable=%t serial=%d), want (true, 2)", usable, updated.Cursor().Serial)
			}
		})
	})

	t.Run("RefreshWhenExpired refreshes immediately when local snapshot is expired", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := signing()
			expired := f.envelope(t, 1, 1, 10*24*time.Hour)
			fresh := f.envelope(t, 1, 2, 0)
			var calls atomic.Int32
			config := f.config()
			config.Embedded = expired
			config.Mirrors = []string{"https://mirror.example/directory"}
			config.RefreshMode = RefreshWhenExpired
			config.Fetch = func(*http.Request) ([]byte, error) {
				calls.Add(1)
				return fresh, nil
			}
			directory, err := New(config)
			if err != nil {
				t.Fatal(err)
			}
			defer directory.Close()
			synctest.Wait()
			snapshot, usable := directory.Snapshot()
			if calls.Load() != 1 || !usable || snapshot.Cursor().Serial != 2 {
				t.Fatalf("expired RefreshWhenExpired = (calls=%d usable=%t serial=%d), want (1, true, 2)", calls.Load(), usable, snapshot.Cursor().Serial)
			}
		})
	})

	t.Run("RefreshPeriodic reuses recent FileCache RefreshedAt across restarts", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := signing()
			embedded := f.envelope(t, 1, 1, 0)
			cache := NewFileCache(filepath.Join(t.TempDir(), "config.json"), f.config().Network)
			current := f.now
			nowFn := func() time.Time { return current }
			var calls atomic.Int32
			makeConfig := func() Config {
				cfg := f.config()
				cfg.Embedded = embedded
				cfg.Mirrors = []string{"https://mirror.example/directory"}
				cfg.Cache = cache
				cfg.Now = nowFn
				cfg.Fetch = func(*http.Request) ([]byte, error) {
					calls.Add(1)
					return embedded, nil
				}
				return cfg
			}

			// First run has no persisted RefreshedAt and refreshes immediately.
			first, err := New(makeConfig())
			if err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			first.Close()
			if calls.Load() != 1 {
				t.Fatalf("cold startup fetches = %d, want 1", calls.Load())
			}

			// Second run 10 minutes later reuses persisted freshness without fetching,
			// while still allowing explicit TriggerRefresh immediately.
			current = f.now.Add(10 * time.Minute)
			second, err := New(makeConfig())
			if err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			if calls.Load() != 1 {
				second.Close()
				t.Fatalf("warm restart within RefreshInterval fetched: calls=%d", calls.Load())
			}
			second.TriggerRefresh()
			synctest.Wait()
			second.Close()
			if calls.Load() != 2 {
				t.Fatalf("TriggerRefresh did not fire on warm restart: calls=%d", calls.Load())
			}

			// Run after RefreshInterval elapses fetches again.
			current = f.now.Add(RefreshInterval)
			third, err := New(makeConfig())
			if err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			third.Close()
			if calls.Load() != 3 {
				t.Fatalf("restart after RefreshInterval did not refresh: calls=%d", calls.Load())
			}

			// A clock jump behind persisted RefreshedAt must not suppress refresh.
			current = f.now.Add(RefreshInterval - time.Minute)
			fourth, err := New(makeConfig())
			if err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			fourth.Close()
			if calls.Load() != 4 {
				t.Fatalf("restart with future RefreshedAt skipped refresh: calls=%d", calls.Load())
			}
		})
	})
}
