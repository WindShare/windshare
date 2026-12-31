package networkruntime

import (
	"context"
	"errors"
	"net/http"
	"net/netip"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/connectivity/networkstate"
	"github.com/windshare/windshare/connectivity/publicdial"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/engine/internal/community"
	"github.com/windshare/windshare/engine/relayconfig"
	"github.com/windshare/windshare/engine/relayprofile"
)

func maintenanceRuntime(t *testing.T) (*Runtime, *fakeNetworkSource) {
	t.Helper()
	source := &fakeNetworkSource{}
	source.setIP("192.0.2.1")
	watcher := networkstate.NewWatcher(networkstate.WatcherConfig{Source: source, Interval: time.Hour})
	t.Cleanup(watcher.Close)
	r, err := New(nil, time.Now, "", diagnostics.Sink{}, watcher)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Close)
	return r, source
}

func TestRelayMaintenanceFollowsDemandAndSettings(t *testing.T) {
	settings := relayconfig.FileStore{Path: filepath.Join(t.TempDir(), "config.json")}
	if err := settings.Replace(relayconfig.Config{Profiles: []relayprofile.Candidate{{
		PublicURL: "https://home.example", Role: relayprofile.Owner, AccessKey: "key",
		Node: relayprofile.NodeIdentity{Platform: "native", NodeKey: ownerPublicKey(1)},
	}}}); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		r, _ := maintenanceRuntime(t)
		r.config.CommunitySettingsPath = settings.Path
		r.config.BootstrapNodes = []string{"https://seed.example"}
		var pulls, owners atomic.Int32
		r.community = community.New("", publicdial.Policy{
			Lookup: func(context.Context, string, string) ([]netip.Addr, error) {
				pulls.Add(1)
				return nil, errors.New("offline")
			},
		}.CommunityClient(), time.Now, diagnostics.Sink{})
		r.httpTransport = roundTripFunc(func(*http.Request) (*http.Response, error) {
			owners.Add(1)
			return nil, errors.New("offline")
		})
		r.startMaintenance()
		check := func(want int32) {
			t.Helper()
			synctest.Wait()
			if pulls.Load() != want || owners.Load() != want {
				t.Fatalf("community pulls=%d owner observations=%d, want %d each", pulls.Load(), owners.Load(), want)
			}
		}
		check(1)
		time.Sleep(30*time.Minute - time.Nanosecond)
		check(1)
		time.Sleep(time.Nanosecond)
		check(2)
		time.Sleep(5 * time.Minute)
		r.SetActivity(Active)
		check(3)
		time.Sleep(time.Minute)
		r.SetActivity(Idle)
		check(3)
		r.SetActivity(Active)
		check(3)
		time.Sleep(time.Minute)
		check(4)
		r.SetActivity(Idle)
		time.Sleep(2 * time.Minute)
		check(4)
		r.RelaySettingsChanged(t.Context())
		check(5)
		r.SetActivity(Active)
		check(5)
		time.Sleep(2 * time.Minute)
		check(6)
	})
}

func TestCloseJoinsBlockedFrontendCheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, _ := maintenanceRuntime(t)
		r.config.LinkHost = "https://link.example"
		finished := make(chan struct{})
		r.httpTransport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			defer close(finished)
			<-req.Context().Done()
			return nil, req.Context().Err()
		})
		r.startMaintenance()
		synctest.Wait()
		start := time.Now()
		r.Close()
		select {
		case <-finished:
			if time.Since(start) != 0 {
				t.Fatal("close waited for probe timeout")
			}
		default:
			t.Fatal("frontend worker outlived runtime")
		}
	})
}

func TestIdleEgressDefersProbesWithoutReusingStaleFailover(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, source := maintenanceRuntime(t)
		r.config.LinkHost, r.config.BackupEntry = "https://link.example", "https://backup.example"
		var probes atomic.Int32
		block := make(chan struct{})
		r.httpTransport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			status := http.StatusOK
			if req.URL.Host == "link.example" {
				switch probes.Add(1) {
				case 1:
					status = http.StatusServiceUnavailable
				case 2:
					select {
					case <-block:
					case <-req.Context().Done():
						return nil, req.Context().Err()
					}
				}
			}
			return &http.Response{StatusCode: status, Body: http.NoBody}, nil
		})
		r.startMaintenance()
		synctest.Wait()
		if r.frontend("").primary != r.config.BackupEntry {
			t.Fatal("startup did not verify the backup")
		}
		change := func(ip string) {
			t.Helper()
			source.setIP(ip)
			for range 2 {
				time.Sleep(networkstate.DefaultDebounce)
				if _, _, err := r.watcher.Step(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			synctest.Wait()
		}
		change("192.0.2.2")
		change("192.0.2.3")
		if probes.Load() != 1 || r.frontend("").primary != r.config.LinkHost {
			t.Fatal("idle egress change probed or retained a stale backup")
		}
		r.SetActivity(Active)
		synctest.Wait()
		start := time.Now()
		intent := relayprofile.UseExplicit([]relayprofile.Candidate{{PublicURL: "https://relay.example"}})
		selection, err := r.Plan(t.Context(), intent, "")
		if err != nil || selection.Frontend != r.config.LinkHost || probes.Load() != 2 || time.Since(start) != 0 {
			t.Fatalf("plan while rechecking: frontend=%q err=%v probes=%d elapsed=%v", selection.Frontend, err, probes.Load(), time.Since(start))
		}
		close(block)
		synctest.Wait()
		change("192.0.2.4")
		if probes.Load() != 3 {
			t.Fatalf("active egress change: got %d primary probes", probes.Load())
		}
	})
}
