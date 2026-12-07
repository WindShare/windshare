package receive

import (
	"sync"
	"time"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/downloadmetrics"
	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/core/transfer/receivecontract"
)

const (
	progressNotifyMinInterval = 250 * time.Millisecond
	speedSampleInterval       = 250 * time.Millisecond
	speedWindowDuration       = 3 * time.Second
	maxSpeedSamples           = 20
)

// Phase represents the coarse execution stage of an active receive task before
// terminal settlement.
type Phase uint8

const (
	PhasePreparing Phase = iota
	PhaseRunning
	PhaseReconnecting
	PhaseStopping
	PhaseFinished
)

// Snapshot is the authoritative, lock-free-to-consume view of a live receive
// task's progress, resolved destination, active content path, and transfer rate.
type Snapshot struct {
	Phase               Phase
	ShareInstance       catalog.ShareInstance
	Operation           receivecontract.OperationID
	Job                 transfer.TransferJobID
	Destination         string
	DestinationAdjusted bool
	Progress            transfer.ReceiveProgressSnapshot
	ContentPath         ContentPath
	BytesPerSecond      uint64
	Connectivity        downloadmetrics.Snapshot
}

type speedSample struct {
	at    time.Time
	bytes uint64
}

// Tracker owns the mutable state projected by ReceiveTask.Snapshot and wakes
// observers through notify whenever state or throttled progress advances.
type Tracker struct {
	mu         sync.Mutex
	snapshot   Snapshot
	notify     func()
	lastNotify time.Time
	samples    []speedSample
	settled    bool
}

func NewTracker(destination string) *Tracker {
	return &Tracker{
		snapshot: Snapshot{
			Phase:       PhasePreparing,
			Destination: destination,
		},
	}
}

func (t *Tracker) BindNotify(notify func()) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.notify = notify
	t.mu.Unlock()
}

func (t *Tracker) Snapshot() Snapshot {
	if t == nil {
		return Snapshot{}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.snapshot
}

func (t *Tracker) SetPhase(phase Phase) {
	if t == nil {
		return
	}
	t.mu.Lock()
	if t.settled || t.snapshot.Phase == phase {
		t.mu.Unlock()
		return
	}
	t.snapshot.Phase = phase
	notify := t.notify
	t.mu.Unlock()
	if notify != nil {
		notify()
	}
}

func (t *Tracker) SetShareInstance(instance catalog.ShareInstance) {
	if t == nil || instance.IsZero() {
		return
	}
	t.mu.Lock()
	if t.settled || t.snapshot.ShareInstance == instance {
		t.mu.Unlock()
		return
	}
	t.snapshot.ShareInstance = instance
	notify := t.notify
	t.mu.Unlock()
	if notify != nil {
		notify()
	}
}

func (t *Tracker) SetTransferIdentity(
	operation receivecontract.OperationID,
	job transfer.TransferJobID,
	destination string,
	destinationAdjusted bool,
) {
	if t == nil {
		return
	}
	t.mu.Lock()
	if t.settled {
		t.mu.Unlock()
		return
	}
	t.snapshot.Operation = operation
	t.snapshot.Job = job
	if destination != "" {
		t.snapshot.Destination = destination
	}
	t.snapshot.DestinationAdjusted = destinationAdjusted
	t.snapshot.Phase = PhaseRunning
	notify := t.notify
	t.mu.Unlock()
	if notify != nil {
		notify()
	}
}

func (t *Tracker) SetContentPath(path ContentPath) {
	if t == nil || path == 0 {
		return
	}
	t.mu.Lock()
	if t.settled || t.snapshot.ContentPath == path {
		t.mu.Unlock()
		return
	}
	t.snapshot.ContentPath = path
	notify := t.notify
	t.mu.Unlock()
	if notify != nil {
		notify()
	}
}

func (t *Tracker) UpdateProgress(
	now time.Time,
	progress transfer.ReceiveProgressSnapshot,
	connectivity downloadmetrics.Snapshot,
	forceNotify bool,
) {
	if t == nil {
		return
	}
	t.mu.Lock()
	if t.settled {
		t.mu.Unlock()
		return
	}
	previous := t.snapshot.Progress
	t.snapshot.Progress = progress
	t.snapshot.Connectivity = connectivity
	t.snapshot.BytesPerSecond = t.recordSpeedLocked(now, progress.NewlyVerifiedBytes)
	// Routine per-file discovery and publication increments must respect the
	// throttle interval so bursts of small files never flood observers at
	// frame-rate; only discovery transitions and exceptional file outcomes wake
	// immediately.
	importantChange := forceNotify ||
		previous.Discovery != progress.Discovery ||
		hasExceptionalOutcomeChange(previous.FileOutcomes, progress.FileOutcomes)
	shouldNotify := importantChange ||
		t.lastNotify.IsZero() ||
		now.Sub(t.lastNotify) >= progressNotifyMinInterval
	var notify func()
	if shouldNotify {
		t.lastNotify = now
		notify = t.notify
	}
	t.mu.Unlock()
	if notify != nil {
		notify()
	}
}

func (t *Tracker) Finish(result Result) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.settled = true
	t.snapshot.Phase = PhaseFinished
	if !result.ShareInstance.IsZero() {
		t.snapshot.ShareInstance = result.ShareInstance
	}
	if !result.Operation.IsZero() {
		t.snapshot.Operation = result.Operation
	}
	if !result.Job.IsZero() {
		t.snapshot.Job = result.Job
	}
	if result.Destination != "" {
		t.snapshot.Destination = result.Destination
	}
	t.snapshot.DestinationAdjusted = result.DestinationAdjusted
	t.snapshot.Progress = result.Transfer.Progress
	t.snapshot.Connectivity = result.Connectivity
	t.snapshot.BytesPerSecond = 0
	notify := t.notify
	t.mu.Unlock()
	if notify != nil {
		notify()
	}
}

func hasExceptionalOutcomeChange(prev, next transfer.FileOutcomeSummary) bool {
	return prev.PausedFiles != next.PausedFiles ||
		prev.CollisionFiles != next.CollisionFiles ||
		prev.FailedFiles != next.FailedFiles ||
		prev.ItemBlockedFiles != next.ItemBlockedFiles ||
		prev.RevisionConflictFiles != next.RevisionConflictFiles ||
		prev.CheckpointInvalidFiles != next.CheckpointInvalidFiles ||
		prev.OwnedObjectUnknownFiles != next.OwnedObjectUnknownFiles
}

func (t *Tracker) recordSpeedLocked(now time.Time, verifiedBytes uint64) uint64 {
	if len(t.samples) > 0 && verifiedBytes < t.samples[len(t.samples)-1].bytes {
		// A new retry attempt resets NewlyVerifiedBytes; restart the window cleanly.
		t.samples = t.samples[:0]
	}
	if len(t.samples) == 0 {
		t.samples = append(t.samples, speedSample{at: now, bytes: verifiedBytes})
		return 0
	}
	lastIdx := len(t.samples) - 1
	switch {
	case !now.After(t.samples[lastIdx].at):
		t.samples[lastIdx].bytes = verifiedBytes
	case len(t.samples) >= 2 && now.Sub(t.samples[lastIdx-1].at) < speedSampleInterval:
		// Coalesce high-frequency progress updates into the active tail bucket so
		// small-file bursts cannot evict older samples and collapse the rolling window.
		t.samples[lastIdx] = speedSample{at: now, bytes: verifiedBytes}
	default:
		t.samples = append(t.samples, speedSample{at: now, bytes: verifiedBytes})
	}
	cutoff := now.Add(-speedWindowDuration)
	keepFrom := 0
	for keepFrom+1 < len(t.samples) && t.samples[keepFrom+1].at.Before(cutoff) {
		keepFrom++
	}
	if keepFrom > 0 {
		t.samples = append(t.samples[:0], t.samples[keepFrom:]...)
	}
	if len(t.samples) > maxSpeedSamples {
		t.samples = append(t.samples[:0], t.samples[len(t.samples)-maxSpeedSamples:]...)
	}
	if len(t.samples) < 2 {
		return 0
	}
	first := t.samples[0]
	last := t.samples[len(t.samples)-1]
	elapsed := last.at.Sub(first.at)
	if elapsed <= 0 || last.bytes <= first.bytes {
		return 0
	}
	delta := last.bytes - first.bytes
	// Compute bytes/sec with nanosecond precision while avoiding uint64 overflow.
	return uint64(float64(delta) / elapsed.Seconds())
}
