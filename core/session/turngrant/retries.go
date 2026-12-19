package turngrant

import (
	"sync"
	"time"

	p "github.com/windshare/windshare/core/session/protocolsession"
)

// Once fast retries run out, only a slow or stalled transfer warrants probing
// again. A long transfer can outlast an outage. Keep probes sparse even when
// an unrelated service has a much shorter quota window.
var issuerBackoff = [...]time.Duration{
	2 * time.Second, 10 * time.Second, 30 * time.Second,
	5 * time.Minute, 10 * time.Minute, 20 * time.Minute, 30 * time.Minute,
}

const fastRetries = 3

// IssuerRetries belongs to one authenticated session. Full demands can race
// across modes, but only the owner of an actual attempt advances the deadline.
type IssuerRetries struct {
	mu       sync.Mutex
	services map[string]issuerRetry
}

type issuerRetry struct {
	failures int
	due      time.Time
}

// Deferred returns the earliest eligible demand class and deadline. A zero
// deadline means the service is ready for this request. A nil schedule is a
// one-shot request (e.g. a targeted renewal with its own retry owner).
func (r *IssuerRetries) Deferred(id string, mode p.TURNMode, now time.Time) (time.Time, bool) {
	if r == nil {
		return time.Time{}, false
	}
	r.mu.Lock()
	state := r.services[id]
	r.mu.Unlock()
	slow := state.failures > fastRetries
	if now.Before(state.due) || (slow && mode != p.TURNAll) {
		return state.due, slow
	}
	return time.Time{}, false
}

func (r *IssuerRetries) Failed(id string, now time.Time) time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.services == nil {
		r.services = make(map[string]issuerRetry)
	}
	state := r.services[id]
	delay := issuerBackoff[min(state.failures, len(issuerBackoff)-1)]
	state.failures = min(state.failures+1, len(issuerBackoff))
	state.due = now.Add(delay)
	r.services[id] = state
	return delay
}

func (r *IssuerRetries) Succeeded(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.services, id)
}
