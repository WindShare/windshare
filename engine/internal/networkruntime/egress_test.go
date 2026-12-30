package networkruntime

import (
	"net/http"
	"net/netip"
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/connectivity/networkstate"
	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/engine/networkconfig"
	"github.com/windshare/windshare/engine/networkdirectory"
	"github.com/windshare/windshare/engine/relayprofile"
	"github.com/windshare/windshare/transport/relayv2"
)

func TestEgressChangeResetsLocalHistoryButPreservesServerWait(t *testing.T) {
	directory := fixtureDirectory(t)
	directory.RefreshMode = networkdirectory.RefreshManual
	directory.Mirrors = []string{"https://mirror.example/directory"}
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		now := func() time.Time { return directory.Now().Add(time.Since(start)) }
		source := &monitorSource{state: networkstate.State{
			Addresses: []networkstate.Address{
				{InterfaceIndex: 1, IP: netip.MustParseAddr("192.0.2.1")},
				{InterfaceIndex: 1, IP: netip.MustParseAddr("2001:db8::1")},
				{InterfaceIndex: 1, IP: netip.MustParseAddr("2001:db8::2")},
			},
			Routes: []networkstate.Route{{InterfaceIndex: 1, Family: 4}},
		}}
		watcher := networkstate.NewWatcher(networkstate.WatcherConfig{Source: source, Now: now, Interval: time.Hour})
		defer watcher.Close()
		r, err := New(&networkconfig.Config{Directory: directory}, now, "", diagnostics.Sink{}, watcher)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		synctest.Wait()
		changed := r.directory.Changed()
		settle := func() {
			t.Helper()
			for range 2 {
				time.Sleep(networkstate.DefaultPollInterval)
				if _, _, err := watcher.Step(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
		}
		plan := func() Selection {
			t.Helper()
			s, err := r.Plan(t.Context(), relayprofile.Plan(nil), "")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(s.ReleaseAuthorization)
			return s
		}
		first := plan()
		node := first.Plan.Network[0]
		observe := r.Observer(first, diagnostics.Sink{})
		observe(node.URL, relayset.Attempt{State: relayset.AttemptStarted})
		deadline := now().Add(time.Minute)
		observe(node.URL, relayset.Attempt{State: relayset.AttemptFailed, ServerRetryAt: deadline,
			Failure: &relayv2.WebSocketDialError{StatusCode: http.StatusServiceUnavailable}})

		source.state.Addresses[2].IP = netip.MustParseAddr("2001:db8::3")
		settle()
		// A new share can read Current before the background change handler runs.
		next := plan()
		retry := next.Plan.Network[0]
		if watcher.Current().GenerationID() != 2 || next.Decision.NetworkGeneration != first.Decision.NetworkGeneration ||
			retry.Identity != node.Identity || !retry.CooldownUntil.After(now()) ||
			!retry.ServerRetryAt.Equal(deadline) || !r.ServerRetryAt(node.Identity).Equal(deadline) {
			t.Fatalf("rotation lost relay history: %+v", next.Decision)
		}
		synctest.Wait()
		select {
		case <-changed:
			t.Fatal("rotation reset directory backoff")
		default:
		}

		source.state.Routes = append(source.state.Routes, networkstate.Route{InterfaceIndex: 1, Family: 6})
		settle()
		next = plan()
		retry = next.Plan.Network[0]
		if !r.ServerRetryAt(node.Identity).Equal(deadline) || !retry.ServerRetryAt.Equal(deadline) ||
			!retry.CooldownUntil.IsZero() || retry.HistoryState() != "unmeasured" {
			t.Fatalf("new egress should retain only the server deadline: %+v", retry)
		}
		synctest.Wait()
		select {
		case <-changed:
		default:
			t.Fatal("new default route did not wake directory discovery")
		}
	})
}
