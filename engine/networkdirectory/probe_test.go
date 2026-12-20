package networkdirectory

import (
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/windshare/windshare/core/nodedirectory"
)

func TestLocalProbeDoesNotReportMissingOrFutureHistoryAsExpired(t *testing.T) {
	f := signing()
	config := f.config()
	now := config.Now()
	config.Now = func() time.Time { return now.Add(-24 * time.Hour) }
	for _, data := range [][]byte{nil, f.envelope(t, 1, 1, 0)} {
		config.Embedded = data
		_, err := ProbeSnapshot(t.Context(), config, LocalOnly)
		if blocked, ok := errors.AsType[*UnavailableError](err); !ok || blocked.Reason != SnapshotUnavailable {
			t.Fatal(err)
		}
	}
}

func TestProbeUsesSignedHistoryInMemoryOnly(t *testing.T) {
	f := signing()
	config := f.config()
	cache := &MemoryCache{}
	config.Cache = cache
	config.Mirrors = []string{"https://mirror.example/network"}
	config.Embedded = f.envelope(t, 2, 1, 10*24*time.Hour)
	reply := f.envelope(t, 1, 200, 0)
	fetches := 0
	config.Fetch = func(*http.Request) ([]byte, error) { fetches++; return reply, nil }
	if _, err := ProbeSnapshot(t.Context(), config, LocalOnly); !errors.Is(err, nodedirectory.ErrExpired) || fetches != 0 {
		t.Fatal("local inspection refreshed expired directory", err, fetches)
	}
	if _, err := ProbeSnapshot(t.Context(), config, RefreshIfNeeded); !errors.Is(err, nodedirectory.ErrRollback) {
		t.Fatal(err)
	}
	reply = f.envelope(t, 2, 2, 0)
	got, err := ProbeSnapshot(t.Context(), config, RefreshIfNeeded)
	if err != nil || got.Cursor().Serial != 2 {
		t.Fatal(got.Cursor(), err)
	}
	if record, _ := cache.Load(t.Context()); record.Cursor.Generation != 0 || len(record.Envelope) > 0 {
		t.Fatal("wrote to live cache")
	}
	cache.record = Record{Cursor: got.Cursor(), Envelope: got.Envelope()}
	cached, err := ProbeSnapshot(t.Context(), config, LocalOnly)
	if err != nil || cached.Cursor() != got.Cursor() || fetches != 2 {
		t.Fatal(cached.Cursor(), fetches, err)
	}
	cache.record.Envelope = []byte("invalid")
	if _, err := ProbeSnapshot(t.Context(), config, RefreshIfNeeded); err == nil || fetches != 2 {
		t.Fatal("used damaged trust history", err)
	}
}

func TestProbeDistinguishesUnprovisionedRootsFromMirrorlessOfflineTrust(t *testing.T) {
	f := signing()
	t.Run("without roots reports Unprovisioned across policies and mirror configs", func(t *testing.T) {
		for _, mirrors := range [][]string{nil, {"https://mirror.example/network"}} {
			for _, policy := range []ProbePolicy{LocalOnly, RefreshIfNeeded} {
				fetches := 0
				config := Config{
					Network: "unprovisioned",
					Mirrors: mirrors,
					Fetch: func(*http.Request) ([]byte, error) {
						fetches++
						return nil, errors.New("unexpected fetch")
					},
				}
				_, err := ProbeSnapshot(t.Context(), config, policy)
				if problem, ok := errors.AsType[*UnavailableError](err); !ok || problem.Reason != Unprovisioned || !problem.RetryAt.IsZero() || fetches != 0 {
					t.Fatalf("mirrors=%v policy=%v err=%v fetches=%d, want Unprovisioned with zero RetryAt and 0 fetches", mirrors, policy, err, fetches)
				}
			}
		}
		// Invalid trust state or embedded data still fails verification before reporting Unprovisioned.
		invalidEmbedded := Config{Network: "fixture", Embedded: f.envelope(t, 1, 1, 0)}
		_, err := ProbeSnapshot(t.Context(), invalidEmbedded, RefreshIfNeeded)
		if problem, ok := errors.AsType[*UnavailableError](err); !ok || problem.Reason != InvalidConfiguration {
			t.Fatalf("embedded snapshot without roots = %v, want InvalidConfiguration", err)
		}
		invalidCache := Config{
			Network: "fixture",
			Cache:   &MemoryCache{record: Record{Cursor: nodedirectory.Cursor{Generation: 1}, Envelope: f.envelope(t, 1, 1, 0)}},
		}
		_, err = ProbeSnapshot(t.Context(), invalidCache, RefreshIfNeeded)
		if problem, ok := errors.AsType[*UnavailableError](err); !ok || problem.Reason != TrustStateInvalid {
			t.Fatalf("cached snapshot without roots = %v, want TrustStateInvalid", err)
		}
	})

	t.Run("roots without mirrors preserve offline usability and expiry diagnostics", func(t *testing.T) {
		for _, policy := range []ProbePolicy{LocalOnly, RefreshIfNeeded} {
			usableCfg := f.config()
			usableCfg.Embedded = f.envelope(t, 1, 1, 0)
			got, err := ProbeSnapshot(t.Context(), usableCfg, policy)
			if err != nil || got.Cursor().Serial != 1 {
				t.Fatalf("policy=%v usable mirrorless probe = (%v, %v)", policy, got.Cursor(), err)
			}

			expiredCfg := f.config()
			expiredCfg.Embedded = f.envelope(t, 1, 1, 10*24*time.Hour)
			if _, err := ProbeSnapshot(t.Context(), expiredCfg, policy); !errors.Is(err, nodedirectory.ErrExpired) {
				t.Fatalf("policy=%v expired mirrorless probe err = %v, want ErrExpired", policy, err)
			}

			missingCfg := f.config()
			_, err = ProbeSnapshot(t.Context(), missingCfg, policy)
			if problem, ok := errors.AsType[*UnavailableError](err); !ok || problem.Reason != SnapshotUnavailable {
				t.Fatalf("policy=%v missing mirrorless probe = %v, want SnapshotUnavailable", policy, err)
			}
		}
	})
}
