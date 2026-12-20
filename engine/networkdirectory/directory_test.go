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

	t.Run("roots without mirrors and expired snapshot reports Unprovisioned", func(t *testing.T) {
		f := signing()
		config := f.config()
		config.Embedded = f.envelope(t, 1, 1, 10*24*time.Hour)
		directory, err := New(config)
		if err != nil {
			t.Fatal(err)
		}
		defer directory.Close()
		failure := directory.Unavailability()
		if failure == nil || failure.Reason != Unprovisioned || !failure.RetryAt.IsZero() {
			t.Fatalf("Unavailability() = %+v, want Unprovisioned with zero RetryAt", failure)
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
			if calls.Load() != 0 {
				t.Fatalf("unprovisioned directory polled: calls=%d", calls.Load())
			}
		})
	})
}

func TestRefreshModeNarrowAndValidation(t *testing.T) {
	modes := []RefreshMode{RefreshPeriodic, RefreshWhenExpired, RefreshManual}
	for i, base := range modes {
		for j, overlay := range modes {
			want := modes[max(i, j)]
			if got := base.Narrow(overlay); got != want {
				t.Fatalf("(%v).Narrow(%v) = %v, want %v", base, overlay, got, want)
			}
		}
	}
	config := signing().config()
	config.RefreshMode = RefreshManual + 1
	var unavailable *UnavailableError
	if _, err := New(config); !errors.As(err, &unavailable) || unavailable.Reason != InvalidConfiguration {
		t.Fatalf("invalid RefreshMode err = %v, want InvalidConfiguration", err)
	}
}

func TestRefreshWhenExpiredSchedulesAtPreGraceExpiryAndBacksOffDuringGrace(t *testing.T) {
	t.Run("fresh snapshot stays silent until pre-grace expiry and avoids tight loop during grace", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := signing()
			initial := f.envelope(t, 1, 1, 0)
			start := time.Now()
			nowFn := func() time.Time { return f.now.Add(time.Since(start)) }
			var calls atomic.Int32
			var serveFresh atomic.Bool
			config := f.config()
			config.Embedded = initial
			config.Mirrors = []string{"https://mirror.example/directory"}
			config.RefreshMode = RefreshWhenExpired
			config.Now = nowFn
			config.Fetch = func(*http.Request) ([]byte, error) {
				calls.Add(1)
				if !serveFresh.Load() {
					return initial, nil
				}
				return f.envelope(t, 1, 2, -time.Since(start)), nil
			}
			directory, err := New(config)
			if err != nil {
				t.Fatal(err)
			}
			defer directory.Close()
			synctest.Wait()
			if calls.Load() != 0 {
				t.Fatalf("RefreshWhenExpired fetched while fresh: calls=%d", calls.Load())
			}
			snapshot, usable := directory.Snapshot()
			if !usable {
				t.Fatal("embedded snapshot should be usable initially")
			}

			// Stay silent until pre-grace expiry (TrustedUntil(0) = ExpiresAt).
			untilExpiry := snapshot.TrustedUntil(0).Sub(nowFn())
			time.Sleep(untilExpiry - time.Second)
			synctest.Wait()
			if calls.Load() != 0 {
				t.Fatalf("RefreshWhenExpired fetched before ExpiresAt: calls=%d", calls.Load())
			}

			// Entering grace triggers a background refresh while the local snapshot remains usable.
			time.Sleep(time.Second)
			synctest.Wait()
			if calls.Load() != 1 {
				t.Fatalf("RefreshWhenExpired did not refresh at ExpiresAt: calls=%d", calls.Load())
			}
			if _, stillUsable := directory.Snapshot(); !stillUsable {
				t.Fatal("local snapshot should remain usable during DefaultGrace window")
			}

			// When mirrors still serve the unrotated grace snapshot, retry at RefreshInterval instead of hot-looping.
			time.Sleep(RefreshInterval - time.Second)
			synctest.Wait()
			if calls.Load() != 1 {
				t.Fatalf("unrotated grace snapshot spun before RefreshInterval: calls=%d", calls.Load())
			}

			// Once mirrors serve a rotated snapshot, nextRefresh jumps to the new TrustedUntil(0).
			serveFresh.Store(true)
			time.Sleep(time.Second)
			synctest.Wait()
			if calls.Load() != 2 {
				t.Fatalf("grace retry did not fire at RefreshInterval: calls=%d", calls.Load())
			}
			updated, usable := directory.Snapshot()
			if !usable || updated.Cursor().Serial != 2 {
				t.Fatalf("post-rotation snapshot = (usable=%t serial=%d), want (true, 2)", usable, updated.Cursor().Serial)
			}
			untilNextExpiry := updated.TrustedUntil(0).Sub(nowFn())
			if untilNextExpiry <= RefreshInterval {
				t.Fatalf("rotated snapshot validity %v did not exceed RefreshInterval %v", untilNextExpiry, RefreshInterval)
			}
			time.Sleep(untilNextExpiry - time.Second)
			synctest.Wait()
			if calls.Load() != 2 {
				t.Fatalf("RefreshWhenExpired fetched before rotated ExpiresAt: calls=%d", calls.Load())
			}
			time.Sleep(time.Second)
			synctest.Wait()
			if calls.Load() != 3 {
				t.Fatalf("RefreshWhenExpired did not refresh at rotated ExpiresAt: calls=%d", calls.Load())
			}
		})
	})

	t.Run("startup inside grace window keeps snapshot usable and refreshes immediately", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := signing()
			inGrace := f.envelope(t, 1, 1, 48*time.Hour)
			fresh := f.envelope(t, 1, 2, 0)
			entered, release := make(chan struct{}), make(chan struct{})
			var calls atomic.Int32
			config := f.config()
			config.Embedded = inGrace
			config.Mirrors = []string{"https://mirror.example/directory"}
			config.RefreshMode = RefreshWhenExpired
			config.Fetch = func(*http.Request) ([]byte, error) {
				if calls.Add(1) == 1 {
					close(entered)
					<-release
				}
				return fresh, nil
			}
			directory, err := New(config)
			if err != nil {
				t.Fatal(err)
			}
			defer directory.Close()
			<-entered
			// While background refresh is in flight, the grace snapshot is immediately usable.
			snapshot, usable := directory.Snapshot()
			if !usable || snapshot.Cursor().Serial != 1 {
				t.Fatalf("in-grace startup snapshot = (usable=%t serial=%d), want (true, 1)", usable, snapshot.Cursor().Serial)
			}
			close(release)
			synctest.Wait()
			updated, usable := directory.Snapshot()
			if calls.Load() != 1 || !usable || updated.Cursor().Serial != 2 {
				t.Fatalf("post-grace startup refresh = (calls=%d usable=%t serial=%d), want (1, true, 2)", calls.Load(), usable, updated.Cursor().Serial)
			}
		})
	})

	t.Run("startup with expired or missing snapshot refreshes immediately", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			embedded func(f signingFixture) []byte
		}{
			{name: "expired", embedded: func(f signingFixture) []byte { return f.envelope(t, 1, 1, 10*24*time.Hour) }},
			{name: "missing", embedded: func(signingFixture) []byte { return nil }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					f := signing()
					fresh := f.envelope(t, 1, 2, 0)
					var calls atomic.Int32
					config := f.config()
					config.Embedded = tc.embedded(f)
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
						t.Fatalf("%s RefreshWhenExpired = (calls=%d usable=%t serial=%d), want (1, true, 2)", tc.name, calls.Load(), usable, snapshot.Cursor().Serial)
					}
				})
			})
		}
	})
}

func TestRefreshManualSkipsBackgroundPollingWhileKeepingExplicitCallsUsable(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stream, err := diagnostics.NewStream(16, nil)
		if err != nil {
			t.Fatal(err)
		}
		f := signing()
		stale := f.envelope(t, 1, 1, 0)
		fresh := f.envelope(t, 1, 2, 0)
		start := time.Now()
		config := f.config()
		config.Embedded = stale
		config.Mirrors = []string{"https://mirror.example/directory"}
		config.RefreshMode = RefreshManual
		config.Now = func() time.Time { return f.now.Add(time.Since(start)) }
		config.Diagnostics = stream.Sink()
		var calls atomic.Int32
		var offline atomic.Bool
		config.Fetch = func(*http.Request) ([]byte, error) {
			calls.Add(1)
			if offline.Load() {
				return nil, errors.New("offline")
			}
			return fresh, nil
		}
		directory, err := New(config)
		if err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if calls.Load() != 0 {
			t.Fatalf("RefreshManual background fetches = %d, want 0", calls.Load())
		}
		// TriggerRefresh must remain a harmless no-op without a background loop.
		directory.TriggerRefresh()
		synctest.Wait()
		if calls.Load() != 0 {
			t.Fatalf("TriggerRefresh polled in RefreshManual: calls=%d", calls.Load())
		}
		lookup := directory.LookupAliases([]string{"missing"})
		if lookup.Failure != nil || lookup.Refresh == nil {
			t.Fatalf("RefreshManual poisoned LookupAliases: %+v", lookup)
		}
		// Explicit failures still throttle immediate repeats and clear on NetworkChanged.
		offline.Store(true)
		var failure *UnavailableError
		if err := directory.Refresh(context.Background()); !errors.As(err, &failure) || failure.RetryAt.IsZero() {
			t.Fatalf("offline explicit Refresh in RefreshManual = %v, want cooldown", err)
		}
		if err := directory.Refresh(context.Background()); !errors.As(err, &failure) || calls.Load() != 1 {
			t.Fatalf("repeat explicit Refresh in RefreshManual bypassed cooldown: err=%v calls=%d", err, calls.Load())
		}
		offline.Store(false)
		directory.NetworkChanged()
		if !directory.RetryAt().IsZero() {
			t.Fatalf("NetworkChanged did not clear RefreshManual cooldown: %v", directory.RetryAt())
		}
		if err := directory.Refresh(context.Background()); err != nil {
			t.Fatalf("explicit Refresh in RefreshManual failed: %v", err)
		}
		snapshot, usable := directory.Snapshot()
		if !usable || snapshot.Cursor().Serial != 2 || calls.Load() != 2 {
			t.Fatalf("after explicit Refresh: usable=%t serial=%d calls=%d", usable, snapshot.Cursor().Serial, calls.Load())
		}
		directory.Close()
		stream.Close()
		var sawCompleted int
		for record := range stream.Records() {
			if record.Name() == "network_directory_refresh_completed" {
				sawCompleted++
				if record.Payload().Get("next_refresh").Present() {
					t.Fatalf("RefreshManual emitted next_refresh: %v", record.Payload())
				}
			}
		}
		if sawCompleted != 2 {
			t.Fatalf("RefreshManual completed diagnostics = %d, want 2", sawCompleted)
		}
	})
}

func TestRefreshPeriodicPollsOnEveryRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := signing()
		initial := f.envelope(t, 1, 1, 0)
		updated := f.envelope(t, 1, 2, 0)
		cache := NewFileCache(filepath.Join(t.TempDir(), "config.json"), f.config().Network)
		var calls atomic.Int32
		makeConfig := func(reply []byte) Config {
			cfg := f.config()
			cfg.Embedded = initial
			cfg.Mirrors = []string{"https://mirror.example/directory"}
			cfg.Cache = cache
			cfg.Fetch = func(*http.Request) ([]byte, error) {
				calls.Add(1)
				return reply, nil
			}
			return cfg
		}

		first, err := New(makeConfig(initial))
		if err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		first.Close()
		if calls.Load() != 1 {
			t.Fatalf("first startup fetches = %d, want 1", calls.Load())
		}

		// A fresh process (e.g. desktop restart or automatic wind share) must
		// still refresh immediately so emergency directory updates apply promptly.
		second, err := New(makeConfig(updated))
		if err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		snapshot, usable := second.Snapshot()
		second.Close()
		if calls.Load() != 2 || !usable || snapshot.Cursor().Serial != 2 {
			t.Fatalf("restart refresh = (calls=%d usable=%t serial=%d), want (2, true, 2)", calls.Load(), usable, snapshot.Cursor().Serial)
		}
	})
}

func TestRefreshWhenExpiredBoundsSleepDriftWithoutNetworkTraffic(t *testing.T) {
	longLivedEnvelope := func(t *testing.T, f signingFixture, serial uint64, issuedAt, expiresAt time.Time) []byte {
		t.Helper()
		certificate, err := nodedirectory.Certify(nodedirectory.Certificate{
			Format:     1,
			Network:    "fixture",
			Generation: 1,
			Key:        base64.RawURLEncoding.EncodeToString(f.online.Public().(ed25519.PublicKey)),
			NotBefore:  issuedAt.Add(-time.Hour),
			ExpiresAt:  expiresAt.Add(30 * 24 * time.Hour),
		}, "root", f.root)
		if err != nil {
			t.Fatal(err)
		}
		payload := nodedirectory.Payload{
			Format:     1,
			Network:    "fixture",
			Generation: 1,
			Serial:     serial,
			IssuedAt:   issuedAt,
			ExpiresAt:  expiresAt,
			Nodes: []nodedirectory.Node{{
				Alias:        "jp1",
				NodeKey:      base64.RawURLEncoding.EncodeToString(f.online.Public().(ed25519.PublicKey)),
				Relay:        "https://jp1.example",
				Roles:        []string{"relay"},
				Zone:         "global",
				Region:       "jp",
				Provider:     "provider",
				Operator:     "operator",
				CapacityMbps: 50,
				Status:       nodedirectory.Active,
			}},
		}
		data, err := nodedirectory.Sign(payload, certificate, f.online, f.roots)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}

	t.Run("recovers within maxScheduleSleep after wall clock jumps past expiry across OS sleep", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := signing()
			const lifetime = 30 * 24 * time.Hour
			initial := longLivedEnvelope(t, f, 1, f.now, f.now.Add(lifetime))
			rotated := longLivedEnvelope(t, f, 2, f.now.Add(lifetime), f.now.Add(2*lifetime))
			start := time.Now()
			var slept atomic.Int64
			nowFn := func() time.Time {
				return f.now.Add(time.Since(start) + time.Duration(slept.Load()))
			}
			var calls atomic.Int32
			config := f.config()
			config.Embedded = initial
			config.Mirrors = []string{"https://mirror.example/directory"}
			config.RefreshMode = RefreshWhenExpired
			config.Now = nowFn
			config.Fetch = func(*http.Request) ([]byte, error) {
				calls.Add(1)
				return rotated, nil
			}
			directory, err := New(config)
			if err != nil {
				t.Fatal(err)
			}
			defer directory.Close()
			synctest.Wait()
			if calls.Load() != 0 {
				t.Fatalf("startup fetched fresh snapshot: calls=%d", calls.Load())
			}

			// Simulate 10 days of OS sleep (exceeding DefaultGrace) while the snapshot is
			// still fresh; the bounded wake must re-sync without issuing mirror traffic.
			slept.Add(int64(10 * 24 * time.Hour))
			time.Sleep(maxScheduleSleep)
			synctest.Wait()
			if calls.Load() != 0 {
				t.Fatalf("bounded early wake before ExpiresAt fetched mirrors: calls=%d", calls.Load())
			}

			// Simulate additional sleep crossing ExpiresAt while monotonic uptime remains
			// far below the 30-day lifetime; refresh must run within maxScheduleSleep
			// while local trust is still inside DefaultGrace.
			slept.Add(int64(20 * 24 * time.Hour))
			time.Sleep(maxScheduleSleep)
			synctest.Wait()
			snapshot, usable := directory.Snapshot()
			if calls.Load() != 1 || !usable || snapshot.Cursor().Serial != 2 {
				t.Fatalf("post-sleep refresh = (calls=%d usable=%t serial=%d), want (1, true, 2)", calls.Load(), usable, snapshot.Cursor().Serial)
			}
		})
	})

	t.Run("bounded early wake does not promote an in-flight alias pass to maintenance", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := signing()
			initial := f.envelope(t, 1, 1, 0)
			start := time.Now()
			nowFn := func() time.Time { return f.now.Add(time.Since(start)) }
			entered, release := make(chan struct{}), make(chan struct{})
			var calls atomic.Int32
			config := f.config()
			config.Embedded = initial
			config.Mirrors = []string{"https://mirror-1.example/directory", "https://mirror-2.example/directory"}
			config.RefreshMode = RefreshWhenExpired
			config.Now = nowFn
			config.Fetch = func(*http.Request) ([]byte, error) {
				if calls.Add(1) == 1 {
					close(entered)
					<-release
					return nil, errors.New("mirror-1 unavailable")
				}
				return initial, nil
			}
			directory, err := New(config)
			if err != nil {
				t.Fatal(err)
			}
			defer directory.Close()
			synctest.Wait()

			// Start an alias-only pass just before the first bounded early wake.
			time.Sleep(maxScheduleSleep - time.Second)
			synctest.Wait()
			aliasCtx, cancelAlias := context.WithCancel(context.Background())
			aliasDone := make(chan error, 1)
			go func() {
				aliasDone <- directory.RefreshAliases(aliasCtx, []string{"unknown"}, nil)
			}()
			<-entered

			// Let the bounded early wake fire while the alias pass is blocked on mirror-1.
			time.Sleep(time.Second)
			synctest.Wait()
			cancelAlias()
			if err := <-aliasDone; !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled alias lookup err = %v, want context.Canceled", err)
			}

			// Releasing mirror-1 must abandon the pass instead of probing mirror-2.
			close(release)
			synctest.Wait()
			if calls.Load() != 1 {
				t.Fatalf("abandoned alias pass probed extra mirrors after early wake: calls=%d, want 1", calls.Load())
			}
		})
	})
}
