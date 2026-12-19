package networkdirectory

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/windshare/windshare/core/nodedirectory"
)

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
	if _, err := ProbeSnapshot(t.Context(), config); !errors.Is(err, nodedirectory.ErrRollback) {
		t.Fatal(err)
	}
	reply = f.envelope(t, 2, 2, 0)
	got, err := ProbeSnapshot(t.Context(), config)
	if err != nil || got.Cursor().Serial != 2 {
		t.Fatal(got.Cursor(), err)
	}
	if record, _ := cache.Load(t.Context()); record.Cursor.Generation != 0 || len(record.Envelope) > 0 {
		t.Fatal("wrote to live cache")
	}
	cache.record = Record{Cursor: got.Cursor(), Envelope: got.Envelope()}
	cached, err := ProbeSnapshot(t.Context(), config)
	if err != nil || cached.Cursor() != got.Cursor() || fetches != 2 {
		t.Fatal(cached.Cursor(), fetches, err)
	}
	cache.record.Envelope = []byte("invalid")
	if _, err := ProbeSnapshot(t.Context(), config); err == nil || fetches != 2 {
		t.Fatal("used damaged trust history", err)
	}
}
