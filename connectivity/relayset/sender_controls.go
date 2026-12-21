package relayset

import (
	"context"
	"sync"

	v2 "github.com/windshare/windshare/relay/protocol/v2"
)

// STOP and RESUME share the relay's control pool with visitors. Separate
// windows keep a stalled reconnect wave from blocking withdrawal. Together
// they fit the default six anonymous handshakes per source, even without a
// resident share. Smaller relays can still ask clients to back off.
const concurrentControlsPerOperation = 3

type controlOperation uint8

const (
	stopControl controlOperation = iota
	resumeControl
)

type controlKey struct {
	relay     v2.RelayIdentity
	operation controlOperation
}

type controlWindow struct {
	slots chan struct{}
	users int
}

// SenderControls bounds bursts across shares of one engine. Its zero value
// is ready to use. Only in-flight handshakes and their waiters retain a relay.
type SenderControls struct {
	mu      sync.Mutex
	windows map[controlKey]*controlWindow
}

func (lifecycle *SenderLifecycle) acquireControl(ctx context.Context, op controlOperation) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	controls := lifecycle.config.Controls
	if controls == nil {
		return func() {}, nil
	}
	key := controlKey{relay: lifecycle.relay, operation: op}
	controls.mu.Lock()
	if controls.windows == nil {
		controls.windows = make(map[controlKey]*controlWindow)
	}
	window := controls.windows[key]
	if window == nil {
		window = &controlWindow{slots: make(chan struct{}, concurrentControlsPerOperation)}
		controls.windows[key] = window
	}
	window.users++
	controls.mu.Unlock()

	// Count waiters too so a release racing a queued dial cannot create
	// two independent windows for the same relay.
	forget := func() {
		controls.mu.Lock()
		window.users--
		if window.users == 0 {
			delete(controls.windows, key)
		}
		controls.mu.Unlock()
	}
	select {
	case window.slots <- struct{}{}:
		release := func() {
			<-window.slots
			forget()
		}
		if err := ctx.Err(); err != nil {
			release()
			return nil, err
		}
		return release, nil
	case <-ctx.Done():
		forget()
		return nil, ctx.Err()
	}
}
