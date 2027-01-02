package cli

import (
	"context"
	"io"
	"time"

	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/pairing"
	"github.com/windshare/windshare/engine"
)

type pickupRegistration struct {
	generation uint64
	err        error
}

// Discovery and activation can take several seconds. Keep observing idle
// attribution while the engine waits, with no extra work for link-only shares.
func requestPickup(ctx context.Context, current *engine.ShareTask, mode engine.PairingMode) <-chan pickupRegistration {
	if mode == 0 || ctx.Err() != nil {
		return nil
	}
	result := make(chan pickupRegistration, 1)
	go func() {
		generation, err := current.OpenPairing(ctx, mode)
		result <- pickupRegistration{generation, err}
	}()
	return result
}

func (a *App) observePublishedShare(ctx context.Context, current *engine.ShareTask, mode engine.PairingMode, runtime *commandRuntime) {
	opening := requestPickup(ctx, current, mode)
	var lastTimeout time.Duration
	var pickup pickupPublication
	for {
		// Subscribe before either snapshot. Attribution can settle after a
		// different relay publishes, and a pickup can precede our first read.
		changed := current.Changes()
		if timeout := current.IdleStatus().Timeout; timeout != lastTimeout {
			runtime.human.RenderIdleTimeout(timeout)
			lastTimeout = timeout
		}
		if pickup.generation != 0 && ctx.Err() == nil {
			pickup.refresh(current, a.Stdout, runtime)
		}
		select {
		case registration := <-opening:
			opening = nil
			if ctx.Err() != nil || current.State() != engine.TaskRunning {
				continue
			}
			if registration.err != nil {
				runtime.human.RenderPickupUnavailable(registration.err)
			} else {
				pickup.generation = registration.generation
			}
		case <-changed:
		case <-current.Done():
			if opening != nil {
				// The share owns registration and cancels it on shutdown.
				<-opening
			}
			return
		}
	}
}

type pickupOffer interface {
	PairingStatus() engine.PairingStatus
	PairingCode(uint64) (pairing.Code, error)
	PickupURL() (string, error)
	ClosePairing(uint64)
}

// Only the generation is retained for credential access. A resume can make
// the first reveal possible but must never print the same secret twice.
type pickupPublication struct {
	generation uint64
	displayed  bool
	previous   engine.PairingStatus
}

func (p *pickupPublication) refresh(offer pickupOffer, stdout io.Writer, runtime *commandRuntime) {
	status := offer.PairingStatus()
	if status.Generation != p.generation {
		p.generation = 0
		return
	}
	if status.Phase == engine.PairingActive && !status.Suspended && !p.displayed {
		page, err := offer.PickupURL()
		if err != nil {
			offer.ClosePairing(p.generation)
			runtime.human.RenderPickupUnavailable(err)
			p.generation = 0
			return
		}
		code, err := offer.PairingCode(p.generation)
		if err != nil {
			// The offer changed after the snapshot. The subscribed change
			// will report consumption, suspension or retirement.
			return
		}
		err = publishPickup(stdout, page, code, status)
		runtime.diagnosticSink().Emit(diagnostics.New("pickup_publication", diagnostics.Fields{
			"generation": diagnostics.Uint(p.generation),
			"reusable":   diagnostics.Bool(status.Mode == engine.ReusablePickup),
			"written":    diagnostics.Bool(err == nil),
		}))
		if err != nil {
			// A partial write may already have disclosed the credential.
			offer.ClosePairing(p.generation)
			runtime.human.RenderPickupOutputFailure()
			p.generation = 0
			return
		}
		p.displayed = true
	}
	if status != p.previous {
		runtime.human.RenderPickupChange(p.previous, status)
		p.previous = status
	}
	if status.Phase != engine.PairingActive && status.Phase != engine.PairingConsumed {
		p.generation = 0
	}
}
