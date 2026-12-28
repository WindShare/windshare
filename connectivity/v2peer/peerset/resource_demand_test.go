package peerset

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/connectivity/nativepeer"
	"github.com/windshare/windshare/connectivity/networkstate"
	"github.com/windshare/windshare/connectivity/reachability"
	"github.com/windshare/windshare/connectivity/v2signal"
	"github.com/windshare/windshare/core/session/protocolsession"
)

func TestMaintainResourcesDeduplicatesStartupAndPreservesConcurrentTransitions(t *testing.T) {
	newMaintenancePath := func(t *testing.T, id byte, controls *fakePathControls) (*Path, *nativepeer.NativePeerConnectivity, context.CancelFunc) {
		t.Helper()
		native := newTestNative(t, nativepeer.Config{
			Monitor:             networkstate.NewMonitor(fakeNetwork{}, time.Nanosecond),
			Now:                 time.Now,
			Reachability:        reachability.New(reachability.Config{Now: time.Now}),
			ObservationCapacity: 32,
		})
		t.Cleanup(func() { _ = native.Close(context.Background()) })
		owner, err := newTestPeerSet(t, Config{})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		return &Path{
			owner:           owner,
			config:          PathConfig{Native: native, Controls: controls},
			key:             pathKey{session: protocolsession.ProtocolSessionID{id}, path: v2signal.PeerPathID{id}},
			ctx:             ctx,
			cancel:          cancel,
			demand:          ContentDemand,
			wake:            make(chan struct{}, 1),
			resourceChanges: make(chan struct{}, 1),
		}, native, cancel
	}

	t.Run("startup setResourceActive before first send and stale wakeup emit one frame", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			controls := &fakePathControls{sent: make(chan []byte, 16)}
			path, _, cancel := newMaintenancePath(t, 45, controls)
			path.setResourceActive(true)

			done := make(chan struct{})
			go path.maintainResources(path.ctx, done)
			defer func() { cancel(); <-done }()

			synctest.Wait()
			demands := drainPeerPathDemands(t, controls.sent)
			if len(demands) != 1 || demands[0].ControlSequence != 1 || demands[0].HoldFor != nativepeer.ControlLifetime {
				t.Fatalf("startup demands = %+v, want single active seq=1", demands)
			}

			// A delayed notification for the already-published version must not re-emit.
			path.signalResourceChange()
			synctest.Wait()
			if extra := drainPeerPathDemands(t, controls.sent); len(extra) != 0 {
				t.Fatalf("stale wakeup emitted redundant demand: %+v", extra)
			}

			time.Sleep(nativepeer.ControlRefresh - time.Nanosecond)
			synctest.Wait()
			if early := drainPeerPathDemands(t, controls.sent); len(early) != 0 {
				t.Fatalf("early refresh demand: %+v", early)
			}
			time.Sleep(time.Nanosecond)
			synctest.Wait()
			refreshed := drainPeerPathDemands(t, controls.sent)
			if len(refreshed) != 1 || refreshed[0].ControlSequence != 2 || refreshed[0].HoldFor != nativepeer.ControlLifetime {
				t.Fatalf("periodic refresh demands = %+v, want single active seq=2", refreshed)
			}
		})
	})

	t.Run("concurrent transitions during SendPeerPathControl and near refresh are never lost", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			controls := &fakePathControls{sent: make(chan []byte, 16)}
			path, native, cancel := newMaintenancePath(t, 46, controls)
			controls.onSend = func(control protocolsession.PeerPathControl) {
				if control.ControlSequence == 1 {
					path.setResourceActive(false)
				}
			}
			path.setResourceActive(true)

			done := make(chan struct{})
			go path.maintainResources(path.ctx, done)
			defer func() { cancel(); <-done }()

			synctest.Wait()
			demands := drainPeerPathDemands(t, controls.sent)
			if len(demands) != 2 || demands[0].HoldFor != nativepeer.ControlLifetime || demands[1].HoldFor != 0 {
				t.Fatalf("initial + mid-send demands = %+v, want [active, zero-hold]", demands)
			}

			path.setResourceActive(true)
			synctest.Wait()
			_ = drainPeerPathDemands(t, controls.sent)
			for len(native.Observations()) > 0 {
				<-native.Observations()
			}

			// Downgrading 1ns before ControlRefresh syncs native demand, emits one
			// zero-hold frame, and resets nextRefresh so the old deadline does not re-emit.
			time.Sleep(nativepeer.ControlRefresh - time.Nanosecond)
			synctest.Wait()
			if err := path.SetDemand(BrowseDemand); err != nil {
				t.Fatal(err)
			}
			time.Sleep(time.Nanosecond)
			synctest.Wait()
			demands = drainPeerPathDemands(t, controls.sent)
			if len(demands) != 1 || demands[0].HoldFor != 0 {
				t.Fatalf("downgrade near refresh demands = %+v, want single zero-hold", demands)
			}
			sawContentFalse := false
			for len(native.Observations()) > 0 {
				obs := <-native.Observations()
				if obs.Lifecycle != nil && obs.Lifecycle.Kind == nativepeer.DemandChanged && !obs.Lifecycle.Content {
					sawContentFalse = true
				}
			}
			if !sawContentFalse {
				t.Fatal("SetDemand(BrowseDemand) did not sync native DemandChanged(Content=false)")
			}

			// Upgrade via SetDemand mid-refresh during SendPeerPathControl: must not be lost.
			controls.mu.Lock()
			controls.onSend = func(control protocolsession.PeerPathControl) {
				if control.HoldFor == 0 {
					controls.mu.Lock()
					controls.onSend = nil
					controls.mu.Unlock()
					_ = path.SetDemand(ContentDemand)
				}
			}
			controls.mu.Unlock()

			time.Sleep(nativepeer.ControlRefresh - time.Nanosecond)
			synctest.Wait()
			demands = drainPeerPathDemands(t, controls.sent)
			if len(demands) != 2 || demands[0].HoldFor != 0 || demands[1].HoldFor != nativepeer.ControlLifetime {
				t.Fatalf("mid-refresh SetDemand demands = %+v, want [zero-hold, active]", demands)
			}
		})
	})

	t.Run("retired native path settles demand transition without busy-spinning", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			controls := &fakePathControls{sent: make(chan []byte, 16)}
			path, native, cancel := newMaintenancePath(t, 47, controls)
			path.setResourceActive(true)

			done := make(chan struct{})
			go path.maintainResources(path.ctx, done)
			defer func() { cancel(); <-done }()

			synctest.Wait()
			_ = drainPeerPathDemands(t, controls.sent)

			revokeBody, err := protocolsession.EncodePeerPathControl(protocolsession.PeerPathControl{
				PeerPathID:          [16]byte(path.key.path),
				NetworkGenerationID: [16]byte{2},
				ControlSequence:     1,
				Kind:                protocolsession.PeerPathRevoke,
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, ok := native.ApplyControl([16]byte(path.key.session), revokeBody); !ok {
				t.Fatal("PeerPathRevoke rejected")
			}

			// A concurrent resourceActive flip while native is retired must settle
			// cleanly so maintainResources still drains Retired and parks until cancel.
			path.setResourceActive(false)
			synctest.Wait()
			select {
			case <-path.wake:
			default:
				t.Fatal("retired path did not wake owner")
			}
			path.mu.Lock()
			retired := path.retired
			path.mu.Unlock()
			if !retired {
				t.Fatal("path.retired = false after PeerPathRevoke")
			}
			if extra := drainPeerPathDemands(t, controls.sent); len(extra) != 0 {
				t.Fatalf("retired path emitted controls: %+v", extra)
			}
		})
	})
}
