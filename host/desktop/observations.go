package desktop

import (
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/engine"
)

type subscription struct {
	snapshots          chan Snapshot
	releaseAccountView func()
}

type observationLog struct {
	OperationID string            `json:"operation_id"`
	TaskID      string            `json:"task_id"`
	Event       string            `json:"event"`
	Payload     diagnostics.Value `json:"payload"`
	Correlation diagnostics.Value `json:"correlation,omitzero"`
}

func (a *Application) observe(operationID string, task shareTask) {
	defer a.readers.Done()
	events := task.Observations()
	// Arm before querying; a commit racing the query closes this generation.
	changed := task.Changes()
	result := task.Snapshot().Result
	a.snapshot()
	for result == nil || events != nil {
		if result != nil {
			changed = nil
		}
		select {
		case <-changed:
			changed = task.Changes()
			result = task.Snapshot().Result
			a.snapshot()
		case record, ok := <-events:
			if !ok {
				events = nil
			} else {
				a.logObservation(operationID, record)
			}
		}
	}
	if a.deps.addDropped != nil {
		a.deps.addDropped(result.Observations.CapacityDropped)
	}
}

func (a *Application) observeReceiveSession(rec *receiveSessionRecord, handle receiveSessionHandle) {
	defer a.readers.Done()
	events := handle.Observations()
	changed := handle.Changes()
	snap := handle.Snapshot()
	a.mu.Lock()
	a.applyReceiveSessionSnapshotLocked(rec, snap)
	a.snapshotLocked()
	a.mu.Unlock()

	for snap.Result == nil || events != nil {
		if snap.Result != nil {
			changed = nil
		}
		select {
		case <-changed:
			changed = handle.Changes()
			snap = handle.Snapshot()
			a.mu.Lock()
			a.applyReceiveSessionSnapshotLocked(rec, snap)
			a.snapshotLocked()
			a.mu.Unlock()
		case record, ok := <-events:
			if !ok {
				events = nil
			} else {
				a.logObservation(rec.id, record)
			}
		}
	}
	if a.deps.addDropped != nil && snap.Result != nil {
		a.deps.addDropped(snap.Result.Observations.CapacityDropped)
	}
}

func (a *Application) observeReceiveTask(tr *receiveTransferRecord, handle receiveTaskHandle) {
	defer a.readers.Done()
	events := handle.Observations()
	changed := handle.Changes()
	snap := handle.Snapshot()
	a.mu.Lock()
	a.applyReceiveTaskSnapshotLocked(tr, handle, snap)
	a.snapshotLocked()
	a.mu.Unlock()

	for snap.Result == nil || events != nil {
		if snap.Result != nil {
			changed = nil
		}
		select {
		case <-changed:
			changed = handle.Changes()
			snap = handle.Snapshot()
			a.mu.Lock()
			a.applyReceiveTaskSnapshotLocked(tr, handle, snap)
			a.snapshotLocked()
			a.mu.Unlock()
		case record, ok := <-events:
			if !ok {
				events = nil
			} else {
				a.logObservation(tr.id, record)
			}
		}
	}
	if a.deps.addDropped != nil && snap.Result != nil {
		a.deps.addDropped(snap.Result.Observations.CapacityDropped)
	}
}

// Engine observations stay in local support logs; control sockets only consume
// authoritative snapshots.
func (a *Application) logObservation(operationID string, record engine.Observation) {
	source, ok := record.Event.(diagnostics.Source)
	if !ok {
		return
	}
	entry := source.DiagnosticRecord()
	if !entry.Valid() {
		return
	}
	a.deps.log("engine.observation", observationLog{
		OperationID: operationID,
		TaskID:      string(record.TaskID),
		Event:       entry.Name(),
		Payload:     entry.Payload(),
		Correlation: entry.Correlation(),
	})
}

func (a *Application) subscribe() (*subscription, func()) {
	a.mu.Lock()
	defer a.mu.Unlock()
	queue := &subscription{snapshots: make(chan Snapshot, 1)}
	a.subscribers[queue] = struct{}{}
	return queue, func() {
		a.mu.Lock()
		delete(a.subscribers, queue)
		queue.hideAccountView()
		a.mu.Unlock()
	}
}
