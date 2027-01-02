package engine

import (
	"context"
	"strings"
	"unicode"

	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/networkendpoint"
	"github.com/windshare/windshare/core/pairing"
	transport "github.com/windshare/windshare/engine/internal/pairing"
	"github.com/windshare/windshare/engine/internal/task"
)

type PickupRequest = transport.PickupRequest

// ParsePickupCode accepts separators found in pasted user input, while the
// protocol parser remains strict about ASCII digits and wire spelling.
func ParsePickupCode(input string) (pairing.Code, error) {
	return pairing.ParseCode(strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) || unicode.Is(unicode.Pd, r) || r == '−' || r == '\ufeff' {
			return -1
		}
		return r
	}, input))
}

var (
	ErrPickupBlocked   = transport.ErrBlocked
	ErrPickupRefused   = transport.ErrRefused
	ErrPickupUncertain = transport.ErrUncertain
)

// ResolvePickup resolves a receiver's frontend base without sender credentials.
func (engine *Engine) ResolvePickup(ctx context.Context, frontend string) (networkendpoint.Pairing, error) {
	return engine.pickups.Directory.Lookup(ctx, frontend)
}

// Pickup returns as soon as Accept retains the capability. Use that same
// capability with OpenReceiveSession or StartReceive for every JOIN retry.
// Cancel ctx when the user abandons or replaces this intent. Once accepted,
// only engine shutdown or the receipt deadline can interrupt confirmation.
func (engine *Engine) Pickup(ctx context.Context, request PickupRequest) error {
	if ctx == nil {
		return ErrPickupBlocked
	}
	engine.mu.Lock()
	if engine.closing {
		engine.mu.Unlock()
		return ErrClosed
	}
	id := engine.nextTaskIDLocked()
	intent, cancel := context.WithCancel(ctx)
	receipt, stop := context.WithCancel(context.Background())
	op := pickupOperation{stop: func() { cancel(); stop() }, done: make(chan struct{})}
	// Pairing belongs to shutdown but needs no transfer capacity, relay
	// discovery refresh or network activity beyond its own /join socket.
	engine.tasks[id] = taskRegistration{task: op}
	engine.mu.Unlock()

	finish := func() {
		op.stop()
		engine.mu.Lock()
		delete(engine.tasks, id)
		close(op.done)
		engine.mu.Unlock()
	}
	client := transport.Client{
		Directory: engine.pickups.Directory,
		Trace:     engine.diagnostics.Bind(diagnostics.Scope{Workflow: "pickup", TaskID: string(id)}),
	}
	// A host callback can unwind before returning a decision. The engine
	// must still be able to drain the operation on shutdown.
	var acknowledge func(context.Context)
	defer func() {
		cancel()
		if acknowledge == nil {
			finish()
		}
	}()
	var err error
	acknowledge, err = client.Receive(intent, request)
	if err != nil {
		return err
	}
	go func() {
		defer finish()
		acknowledge(receipt)
	}()
	return nil
}

type pickupOperation struct {
	stop context.CancelFunc
	done chan struct{}
}

func (op pickupOperation) Stop(task.StopReason)  { op.stop() }
func (op pickupOperation) Done() <-chan struct{} { return op.done }
