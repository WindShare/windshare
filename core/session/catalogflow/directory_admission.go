package catalogflow

import (
	"container/list"
	"context"
	"errors"

	"github.com/windshare/windshare/core/diagnostics"
)

// Bound retained requests independently of the cache. A shared snapshot
// consumes one queue entry regardless of the number of callers joining it.
const maxPendingDirectoryRequests = 4_096

var ErrDirectoryQueueFull = errors.New("catalog directory request queue is full")

// Slots cover a complete shared snapshot load or one direct cursor read. They
// never span idle cursors or file transfers. Client.mu orders handoff with
// cancellation and Stop, so queued work needs no worker goroutine.
type directoryAdmission struct {
	limit       int
	active      int
	pending     list.List // Internal wakeups run under Client.mu.
	diagnostics diagnostics.Sink
}

func (a *directoryAdmission) tryAcquire() (bool, error) {
	if a.active < a.limit {
		a.active++
		return true, nil
	}
	if a.pending.Len() >= maxPendingDirectoryRequests {
		a.trace("queue_full")
		return false, ErrDirectoryQueueFull
	}
	return false, nil
}

func (a *directoryAdmission) enqueue(resume func()) *list.Element {
	queued := a.pending.PushBack(resume)
	if a.pending.Len() == 1 {
		a.trace("waiting")
	}
	return queued
}

func (a *directoryAdmission) remove(queued *list.Element) {
	a.pending.Remove(queued)
	if a.pending.Len() == 0 {
		a.trace("drained")
	}
}

func (a *directoryAdmission) trace(transition string) {
	if a.diagnostics.Enabled() {
		a.diagnostics.Emit(diagnostics.New("catalog.directory_admission", diagnostics.Fields{
			"transition": diagnostics.Text(transition),
			"active":     diagnostics.Uint(uint64(a.active)),
			"pending":    diagnostics.Uint(uint64(a.pending.Len())),
			"limit":      diagnostics.Uint(uint64(a.limit)),
		}))
	}
}

func (a *directoryAdmission) wakeNext() {
	next := a.pending.Front()
	resume := next.Value.(func())
	a.remove(next)
	resume()
}

func (a *directoryAdmission) release() {
	if a.pending.Len() == 0 {
		a.active--
		return
	}
	// Transfer the slot directly so a new request cannot overtake a waiter.
	a.wakeNext()
}

func (c *Client) startLoadLocked(call *loadCall) {
	call.queued = nil
	if c.stopped {
		// Queued snapshots have no transport worker to observe cancellation.
		delete(c.inflight, call.directory)
		call.cancel()
		call.err = ErrClientClosed
		close(call.done)
		return
	}
	// Stop freezes admission under the same lock before Close joins the workers.
	c.loads.Add(1)
	go c.runLoad(call)
}

func (c *Client) cancelLoadLocked(call *loadCall) {
	if call.queued != nil {
		c.directories.remove(call.queued)
		delete(c.inflight, call.directory)
		call.queued = nil
	}
	call.cancel()
}

func (c *Client) acquireCursorSlotLocked(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if acquired, err := c.directories.tryAcquire(); acquired || err != nil {
		return err
	}
	ready := make(chan struct{})
	queued := c.directories.enqueue(func() { close(ready) })
	c.mu.Unlock()
	select {
	case <-ctx.Done():
	case <-ready:
	}
	c.mu.Lock()
	if c.stopped {
		return ErrClientClosed
	}
	if err := ctx.Err(); err != nil {
		// Cancellation may have raced a handoff while we reacquired the lock.
		select {
		case <-ready:
			c.directories.release()
		default:
			c.directories.remove(queued)
		}
		return err
	}
	return nil
}
