package receive

import (
	"testing"
	"time"

	"github.com/windshare/windshare/core/downloadmetrics"
	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/core/transfer/receivecontract"
)

func TestTrackerProjectsProgressSpeedThrottlingAndSettlement(t *testing.T) {
	tracker := NewTracker("/tmp/out")
	notifications := 0
	tracker.BindNotify(func() { notifications++ })

	initial := tracker.Snapshot()
	if initial.Phase != PhasePreparing || initial.Destination != "/tmp/out" {
		t.Fatalf("initial snapshot = %+v", initial)
	}

	var opID receivecontract.OperationID
	opID[0] = 7
	var jobID transfer.TransferJobID
	jobID[0] = 9
	tracker.SetTransferIdentity(opID, jobID, "/tmp/out/photo.jpg", true)
	if notifications != 1 {
		t.Fatalf("identity notifications = %d, want 1", notifications)
	}

	t0 := time.Unix(100, 0)
	tracker.UpdateProgress(t0, transfer.ReceiveProgressSnapshot{
		Discovery:          transfer.DiscoveryOpen,
		DiscoveredFiles:    1,
		DiscoveredBytes:    1000,
		NewlyVerifiedBytes: 0,
		CountersExact:      true,
	}, downloadmetrics.Snapshot{}, false)
	if notifications != 2 {
		t.Fatalf("first progress notifications = %d, want 2", notifications)
	}

	// Within the throttle window with no structural progress change, snapshot
	// still updates bytes/speed while coalescing duplicate observer wakeups.
	tracker.UpdateProgress(t0.Add(50*time.Millisecond), transfer.ReceiveProgressSnapshot{
		Discovery:          transfer.DiscoveryOpen,
		DiscoveredFiles:    1,
		DiscoveredBytes:    1000,
		NewlyVerifiedBytes: 100,
		CountersExact:      true,
	}, downloadmetrics.Snapshot{}, false)
	if notifications != 2 {
		t.Fatalf("throttled progress notifications = %d, want 2", notifications)
	}
	snap := tracker.Snapshot()
	if snap.BytesPerSecond != 2000 {
		t.Fatalf("speed = %d B/s, want 2000", snap.BytesPerSecond)
	}

	// Past throttle interval notifies again.
	tracker.UpdateProgress(t0.Add(500*time.Millisecond), transfer.ReceiveProgressSnapshot{
		Discovery:          transfer.DiscoveryComplete,
		DiscoveredFiles:    1,
		DiscoveredBytes:    1000,
		NewlyVerifiedBytes: 500,
		CountersExact:      true,
	}, downloadmetrics.Snapshot{}, false)
	if notifications != 3 {
		t.Fatalf("post-interval notifications = %d, want 3", notifications)
	}
	snap = tracker.Snapshot()
	if snap.BytesPerSecond != 1000 {
		t.Fatalf("speed after 500ms = %d B/s, want 1000", snap.BytesPerSecond)
	}

	// Content path change wakes immediately.
	tracker.SetContentPath(ContentPathDirect)
	if notifications != 4 || tracker.Snapshot().ContentPath != ContentPathDirect {
		t.Fatalf("content path snapshot = %+v notifications=%d", tracker.Snapshot(), notifications)
	}

	// Retry attempt resetting NewlyVerifiedBytes restarts the speed window.
	tracker.UpdateProgress(t0.Add(time.Second), transfer.ReceiveProgressSnapshot{
		Discovery:          transfer.DiscoveryComplete,
		DiscoveredFiles:    1,
		DiscoveredBytes:    1000,
		NewlyVerifiedBytes: 100,
		CountersExact:      true,
	}, downloadmetrics.Snapshot{}, true)
	if tracker.Snapshot().BytesPerSecond != 0 {
		t.Fatalf("reset speed = %d, want 0", tracker.Snapshot().BytesPerSecond)
	}

	tracker.Finish(Result{
		Operation:   opID,
		Job:         jobID,
		Destination: "/tmp/out/photo.jpg",
		Transfer: transfer.JobResult{
			Progress: transfer.ReceiveProgressSnapshot{
				Discovery:       transfer.DiscoveryComplete,
				DiscoveredFiles: 1,
				DiscoveredBytes: 1000,
				PublishedFiles:  1,
				PublishedBytes:  1000,
				VerifiedBytes:   1000,
				CountersExact:   true,
			},
		},
	})
	final := tracker.Snapshot()
	if final.Phase != PhaseFinished || final.BytesPerSecond != 0 || final.Progress.PublishedFiles != 1 {
		t.Fatalf("final snapshot = %+v", final)
	}
}
