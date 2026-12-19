package networkdirectory

import (
	"context"
	"errors"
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
	config.Fetch = func(context.Context, string) ([]byte, error) { fetches++; return reply, nil }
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
