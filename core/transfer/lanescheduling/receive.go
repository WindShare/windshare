package lanescheduling

import (
	"slices"
	"time"
)

// ReceiveWindow owns unfinished responses, independently of authenticated
// plaintext or output retention. Its caller serializes access with lane state.
type ReceiveWindow struct {
	responses          []*ReceivePermit
	samples            deliverySamples
	probeCooldownStart time.Time
	active             uint32
	receiving          uint32
	remaining          uint64
}

type ReceivePermit struct {
	window       *ReceiveWindow
	started      time.Time
	lastReceipt  time.Time
	totalBytes   uint64
	reserved     deliveryCost
	remaining    uint64
	firstReceipt time.Time
	receiving    bool
	completed    bool
	closed       bool
}

func (w *ReceiveWindow) UnfinishedBytes() uint64 { return w.remaining }

// Reservation reports the frozen estimate even if subsequent receipts
// have already changed the lane's evidence by the time dispatch is logged.
func (p *ReceivePermit) Reservation() (unqueued, overlap time.Duration) {
	return p.reserved.after(0), p.reserved.startup
}

func (w *ReceiveWindow) Available() bool {
	ahead := receiveAheadBytes(&w.samples, w.receiving > 0)
	return w.active == 0 || (ahead > 0 && float64(w.remaining) <= ahead)
}

func (w *ReceiveWindow) TryReserve(bytes uint64, now time.Time) *ReceivePermit {
	if bytes == 0 || !w.Available() {
		return nil
	}
	// Silent active lanes also need fresh receipt before refilling a pipeline.
	load := w.samples.load(now)
	if load.Evidence.Stale() {
		w.samples = deliverySamples{}
	} else if load.Evidence == DeliveryResponse {
		w.samples.lastService = time.Time{}
	}
	w.active++
	w.remaining += bytes
	permit := &ReceivePermit{window: w, started: now, remaining: bytes,
		totalBytes: bytes, reserved: requestCost(load, bytes)}
	w.responses = append(w.responses, permit)
	return permit
}

// Receive updates every fragment's supply estimate and reports a blocked-to-ready
// transition. Waiters check and reserve under the same owner lock, so another
// broadcast is unnecessary while capacity stays available.
func (p *ReceivePermit) Receive(bytes uint64, now time.Time) bool {
	if p == nil || p.closed || p.completed || bytes == 0 {
		return false
	}
	// Trailing record framing can arrive after the plaintext budget reaches
	// zero; refresh attempt liveness without feeding tiny overhead tails into
	// the throughput estimator.
	p.lastReceipt = now
	received := min(bytes, p.remaining)
	if received == 0 {
		return false
	}
	w := p.window
	wasAvailable := w.Available()
	p.remaining -= received
	w.remaining -= received
	if p.firstReceipt.IsZero() || w.samples.lastReceipt.IsZero() {
		w.samples.first(now, p.started, received, w.receiving > 0)
		if p.firstReceipt.IsZero() {
			p.firstReceipt = now
		}
	} else {
		w.samples.continuation(now, received, p.remaining == 0 && w.receiving == 1)
	}
	if p.remaining > 0 && !p.receiving {
		p.receiving = true
		w.receiving++
	}
	if p.remaining == 0 {
		w.samples.delivered(now, p.started, p.firstReceipt, p.totalBytes)
		if p.receiving {
			p.receiving = false
			w.receiving--
		}
	}
	return !wasAvailable && w.Available()
}

func (p *ReceivePermit) Complete(now time.Time) {
	if p == nil || p.closed || p.completed {
		return
	}
	// A lane without receipt callbacks can still establish response latency.
	// Settlement after a partial callback is not another wire fragment.
	if p.firstReceipt.IsZero() {
		p.Receive(p.remaining, now)
	} else if p.remaining > 0 {
		p.lastReceipt = now
		p.window.remaining -= p.remaining
		p.remaining = 0
		p.receiving = false
		p.window.receiving--
	}
	p.completed = true
}

// Settle records the request's start, even if overlapping requests finish out
// of order. Only an authenticated winner can cut a trial short without using
// the lane's read-ahead opportunity. Global exploration is charged at dispatch.
func (p *ReceivePermit) Settle(outcome SamplingOutcome, now time.Time) {
	if p == nil || p.closed {
		return
	}
	if outcome == SampleCompleted {
		p.Complete(now)
	}
	if (outcome != SampleSuperseded || !p.firstReceipt.IsZero()) && p.started.After(p.window.probeCooldownStart) {
		p.window.probeCooldownStart = p.started
	}
	p.Close()
}

func (p *ReceivePermit) Close() {
	if p == nil || p.closed {
		return
	}
	p.closed = true
	p.window.active--
	p.window.responses = slices.DeleteFunc(p.window.responses, func(other *ReceivePermit) bool { return other == p })
	p.window.remaining -= p.remaining
	if p.receiving {
		p.window.receiving--
	}
}
