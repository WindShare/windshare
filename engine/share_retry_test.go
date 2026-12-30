package engine

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/windshare/windshare/engine/relayprofile"
)

func TestConfiguredSharingRespectsPriorUpgradeDeadline(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Retry-After", "3600")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer server.Close()
	app := newTestEngine(t, Config{Share: ShareDependencies{
		Peers:       func() (SharePeers, error) { return &facadePeers{}, nil },
		PollNetwork: func(ctx context.Context, _ func()) { <-ctx.Done() },
	}})
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	for i, intent := range []relayprofile.Intent{
		relayprofile.UseExplicit([]relayprofile.Candidate{{PublicURL: server.URL}}),
		relayprofile.OnlyConfigured([]relayprofile.Candidate{{PublicURL: server.URL + "/"}}),
		relayprofile.Plan([]relayprofile.Candidate{{PublicURL: server.URL}}),
	} {
		task, err := app.StartShare(ctx, ShareRequest{Source: tempShareSource(t), RelayIntent: intent})
		if err != nil {
			t.Fatal(err)
		}
		defer task.StopShare()
		for {
			changed := task.Changes()
			snapshot := task.Snapshot()
			if calls.Load() > 1 || snapshot.StartupError != nil {
				t.Fatalf("share %d, attempts = %d, startup error = %v", i, calls.Load(), snapshot.StartupError)
			}
			if snapshot.StartupRetryAt.After(time.Now().Add(59 * time.Minute)) {
				break
			}
			select {
			case <-changed:
			case <-ctx.Done():
				t.Fatalf("share %d never reported the server wait", i)
			}
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("upgrades = %d", calls.Load())
	}
}
