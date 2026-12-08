package receive

import (
	"testing"
	"time"

	"github.com/windshare/windshare/core/catalog"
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

func TestTrackerThrottlesSmallFileBurstsAndKeepsRollingSpeedWindow(t *testing.T) {
	tracker := NewTracker("/tmp/out")
	notifications := 0
	tracker.BindNotify(func() { notifications++ })

	t0 := time.Unix(200, 0)
	tracker.UpdateProgress(t0, transfer.ReceiveProgressSnapshot{
		Discovery:          transfer.DiscoveryOpen,
		DiscoveredFiles:    1,
		DiscoveredBytes:    1000,
		NewlyVerifiedBytes: 0,
		CountersExact:      true,
	}, downloadmetrics.Snapshot{}, false)
	if notifications != 1 {
		t.Fatalf("initial notifications = %d, want 1", notifications)
	}

	// Simulate 100 small files discovered and published over 200ms (2ms apart).
	// Routine per-file counter growth must stay throttled within the 250ms cadence,
	// and the rolling speed window must retain the t0 anchor rather than collapsing.
	for i := uint64(1); i <= 100; i++ {
		at := t0.Add(time.Duration(i*2) * time.Millisecond)
		tracker.UpdateProgress(at, transfer.ReceiveProgressSnapshot{
			Discovery:          transfer.DiscoveryOpen,
			DiscoveredFiles:    i + 1,
			DiscoveredBytes:    (i + 1) * 1000,
			PublishedFiles:     i,
			PublishedBytes:     i * 1000,
			VerifiedBytes:      i * 1000,
			NewlyVerifiedBytes: i * 1000,
			FileOutcomes:       transfer.FileOutcomeSummary{DownloadedFiles: i},
			CountersExact:      true,
		}, downloadmetrics.Snapshot{}, false)
	}
	if notifications != 1 {
		t.Fatalf("notifications during 200ms burst = %d, want 1", notifications)
	}
	// Follow with 30 metadata-only discovery events over 30ms (0 new bytes);
	// speed must not collapse to 0 because the rolling window still spans t0.
	for i := uint64(1); i <= 30; i++ {
		at := t0.Add(200*time.Millisecond + time.Duration(i)*time.Millisecond)
		tracker.UpdateProgress(at, transfer.ReceiveProgressSnapshot{
			Discovery:          transfer.DiscoveryOpen,
			DiscoveredFiles:    101 + i,
			DiscoveredBytes:    (101 + i) * 1000,
			PublishedFiles:     100,
			PublishedBytes:     100_000,
			VerifiedBytes:      100_000,
			NewlyVerifiedBytes: 100_000,
			FileOutcomes:       transfer.FileOutcomeSummary{DownloadedFiles: 100},
			CountersExact:      true,
		}, downloadmetrics.Snapshot{}, false)
	}
	if got := tracker.Snapshot().BytesPerSecond; got == 0 {
		t.Fatalf("speed collapsed to 0 during metadata burst")
	}

	// Exceptional file failures must still wake observers immediately.
	tracker.UpdateProgress(t0.Add(240*time.Millisecond), transfer.ReceiveProgressSnapshot{
		Discovery:          transfer.DiscoveryOpen,
		DiscoveredFiles:    131,
		DiscoveredBytes:    131_000,
		PublishedFiles:     100,
		PublishedBytes:     100_000,
		VerifiedBytes:      100_000,
		NewlyVerifiedBytes: 100_000,
		FileOutcomes: transfer.FileOutcomeSummary{
			DownloadedFiles: 100,
			FailedFiles:     1,
		},
		CountersExact: true,
	}, downloadmetrics.Snapshot{}, false)
	if notifications != 2 {
		t.Fatalf("notifications after file failure = %d, want 2", notifications)
	}

	// Advancing past the speed window with no additional bytes cleanly decays speed to 0.
	for step := 1; step <= 14; step++ {
		at := t0.Add(time.Duration(step) * 300 * time.Millisecond)
		tracker.UpdateProgress(at, transfer.ReceiveProgressSnapshot{
			Discovery:          transfer.DiscoveryOpen,
			DiscoveredFiles:    131,
			DiscoveredBytes:    131_000,
			PublishedFiles:     100,
			PublishedBytes:     100_000,
			VerifiedBytes:      100_000,
			NewlyVerifiedBytes: 100_000,
			FileOutcomes: transfer.FileOutcomeSummary{
				DownloadedFiles: 100,
				FailedFiles:     1,
			},
			CountersExact: true,
		}, downloadmetrics.Snapshot{}, false)
	}
	if got := tracker.Snapshot().BytesPerSecond; got != 0 {
		t.Fatalf("stalled speed = %d B/s, want 0", got)
	}
}

func TestTrackerProjectsAndPreservesShareInstance(t *testing.T) {
	tracker := NewTracker("/tmp/out")
	notifications := 0
	tracker.BindNotify(func() { notifications++ })

	// Zero ShareInstance is ignored without waking observers.
	tracker.SetShareInstance(catalog.ShareInstance{})
	if notifications != 0 || !tracker.Snapshot().ShareInstance.IsZero() {
		t.Fatalf("zero share instance updated snapshot = %+v notifications=%d", tracker.Snapshot(), notifications)
	}

	var shareInst catalog.ShareInstance
	shareInst[0] = 0x5A
	tracker.SetShareInstance(shareInst)
	if notifications != 1 || tracker.Snapshot().ShareInstance != shareInst {
		t.Fatalf("share instance snapshot = %+v notifications=%d", tracker.Snapshot(), notifications)
	}

	// Repeating the same ShareInstance is idempotent.
	tracker.SetShareInstance(shareInst)
	if notifications != 1 {
		t.Fatalf("duplicate share instance woke observers: %d", notifications)
	}

	// Finish without Result.ShareInstance preserves the latched value.
	tracker.Finish(Result{Destination: "/tmp/out/file.bin"})
	if tracker.Snapshot().ShareInstance != shareInst {
		t.Fatalf("terminal snapshot lost share instance: %+v", tracker.Snapshot())
	}

	// Finish with Result.ShareInstance populates it when SetShareInstance was never called.
	tracker2 := NewTracker("/tmp/out")
	tracker2.Finish(Result{ShareInstance: shareInst, Destination: "/tmp/out/file.bin"})
	if tracker2.Snapshot().ShareInstance != shareInst {
		t.Fatalf("terminal snapshot missing result share instance: %+v", tracker2.Snapshot())
	}
}
