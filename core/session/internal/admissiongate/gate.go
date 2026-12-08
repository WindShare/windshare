// Package admissiongate joins short-lived work before its owner's resources are released.
package admissiongate

import (
	"context"
	"sync"
)

// Gate's zero value admits work. Sealing is permanent; role-specific shutdown
// and the lifetime of resources transferred by admitted work remain with the owner.
type Gate struct {
	mu       sync.Mutex
	sealed   bool
	sealDone chan struct{}
	nextID   uint64
	cancels  map[uint64]context.CancelFunc
	pending  sync.WaitGroup
}

// Begin borrows the caller's context without making it the gate's lifetime.
// The returned release must follow all cleanup, even after context cancellation.
func (gate *Gate) Begin(caller context.Context) (context.Context, func(), bool) {
	if gate == nil || caller == nil {
		return nil, nil, false
	}
	ctx, cancel := context.WithCancel(caller)
	gate.mu.Lock()
	if gate.sealed {
		gate.mu.Unlock()
		cancel()
		return nil, nil, false
	}
	if gate.cancels == nil {
		gate.cancels = make(map[uint64]context.CancelFunc)
	}
	gate.nextID++
	id := gate.nextID
	gate.cancels[id] = cancel
	// Admission and sealing share the lock so Close cannot race a late Add.
	gate.pending.Add(1)
	gate.mu.Unlock()

	return ctx, sync.OnceFunc(func() {
		gate.mu.Lock()
		delete(gate.cancels, id)
		gate.mu.Unlock()
		cancel()
		gate.pending.Done()
	}), true
}

// Seal rejects new work and synchronously cancels all admitted contexts before
// returning, without waiting for admitted cleanup. Every caller—including a
// concurrent Seal or Close that loses shutdown ownership and returns false—
// observes ctx.Err() != nil on return. Cancellation runs outside gate.mu so
// release and Begin cannot deadlock with custom caller contexts during cancel.
// Only the first caller returns true, allowing one owner to initiate shutdown.
func (gate *Gate) Seal() bool {
	if gate == nil {
		return false
	}
	gate.mu.Lock()
	if gate.sealed {
		done := gate.sealDone
		gate.mu.Unlock()
		if done != nil {
			<-done
		}
		return false
	}
	gate.sealed = true
	cancels := gate.cancels
	gate.cancels = nil
	var done chan struct{}
	if len(cancels) > 0 {
		done = make(chan struct{})
		gate.sealDone = done
	}
	gate.mu.Unlock()

	if done != nil {
		defer close(done)
		// Cancel each admitted context directly rather than via context.AfterFunc
		// so every caller returning from Seal (including reentrant BeginClose
		// callbacks and concurrent losing Seal callers) immediately observes
		// ctx.Err() != nil without a goroutine scheduling race.
		for _, cancel := range cancels {
			cancel()
		}
	}
	return true
}

// Close also seals the gate, so joining never depends on a caller remembering
// a separate admission barrier. Concurrent closes join the same admitted work.
func (gate *Gate) Close() {
	if gate == nil {
		return
	}
	gate.Seal()
	gate.pending.Wait()
}
