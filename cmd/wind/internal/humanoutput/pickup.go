package humanoutput

import (
	"errors"
	"time"

	"github.com/windshare/windshare/cmd/wind/internal/command"
	"github.com/windshare/windshare/cmd/wind/internal/terminalcanvas"
	"github.com/windshare/windshare/engine"
)

// Transport and writer errors can quote credentials. Only known failure
// classes cross into human output, even in verbose mode.
func (renderer *Renderer) RenderPickupUnavailable(err error) {
	message := "Could not issue a pickup code."
	switch {
	case errors.Is(err, engine.ErrPairingLoginRequired):
		message = "Sign in with " + command.Name + " account login <username> to enable repeated pickups, or use --code for a single pickup."
	case errors.Is(err, engine.ErrPairingService):
		message = "Pickup codes are unavailable on this frontend."
	case errors.Is(err, engine.ErrPairingBusy):
		message = "The pickup service is busy."
	case errors.Is(err, engine.ErrPairingDenied):
		message = "The pickup service denied this code request."
	case errors.Is(err, engine.ErrPairingUnavailable):
		message = "Could not reach the pickup service."
	}
	renderer.pickupWarning(message)
}

func (renderer *Renderer) RenderPickupOutputFailure() {
	renderer.pickupWarning("Could not print the pickup code. The code has been disabled.")
}

func (renderer *Renderer) pickupWarning(message string) {
	if renderer == nil {
		return
	}
	renderer.mu.Lock()
	defer renderer.mu.Unlock()
	symbols := SelectSymbols(renderer.capabilities.Snapshot().Unicode)
	renderer.insert(statusLine(symbols.Warning, message+" Link sharing continues.", terminalcanvas.StyleWarning))
}

func (renderer *Renderer) RenderPickupChange(previous, current engine.PairingStatus) {
	if renderer == nil {
		return
	}
	renderer.mu.Lock()
	defer renderer.mu.Unlock()
	symbols := SelectSymbols(renderer.capabilities.Snapshot().Unicode)
	if current.Mode == engine.ReusablePickup {
		// Changes can coalesce. The cumulative count and latest outcome
		// remain authoritative even when more than one receiver finished.
		if current.Confirmed != previous.Confirmed {
			message := "Confirmed pickups: " + formatCount(current.Confirmed)
			if current.LastDelivery == engine.DeliveryConfirmed {
				message += " (latest at " + current.LastDeliveryAt.Local().Format(time.TimeOnly) + ")"
			}
			renderer.insert(statusLine(symbols.Success, message, terminalcanvas.StyleSuccess))
		}
		if current.LastDelivery == engine.DeliveryUnconfirmed &&
			(current.LastDelivery != previous.LastDelivery || current.LastDeliveryAt != previous.LastDeliveryAt) {
			message := "Pickup unconfirmed at " + current.LastDeliveryAt.Local().Format(time.TimeOnly) + ". The receiver may have access."
			renderer.insert(statusLine(symbols.Warning, message, terminalcanvas.StyleWarning))
		}
	}
	switch current.Phase {
	case engine.PairingActive, engine.PairingConsumed:
		if renderer.verbose && previous.Phase != current.Phase && current.Phase == engine.PairingConsumed {
			renderer.insert(statusLine(symbols.Waiting, "One-time code used. Waiting for confirmation.", terminalcanvas.StyleMuted))
		}
		if current.Suspended != previous.Suspended {
			if current.Suspended {
				renderer.insert(statusLine(symbols.Paused, "Pickup interrupted. Reconnecting"+symbols.Ellipsis, terminalcanvas.StyleMuted))
			} else {
				renderer.insert(statusLine(symbols.Success, "Pickup reconnected.", terminalcanvas.StyleSuccess))
			}
		}
	case engine.PairingConfirmed:
		renderer.insert(statusLine(symbols.Success, "Pickup confirmed. The one-time code has been used.", terminalcanvas.StyleSuccess))
	case engine.PairingUnconfirmed:
		renderer.insert(statusLine(symbols.Warning, "One-time code used. Delivery unconfirmed. The receiver may have access.", terminalcanvas.StyleWarning))
	case engine.PairingExhausted:
		renderer.insert(statusLine(symbols.Warning, "Too many failed attempts. Pickup code disabled.", terminalcanvas.StyleWarning))
	case engine.PairingExpired:
		renderer.insert(statusLine(symbols.Waiting, "Pickup code expired. Link sharing continues.", terminalcanvas.StyleMuted))
	case engine.PairingLost:
		renderer.insert(statusLine(symbols.Warning, "Could not restore the pickup code. Link sharing continues.", terminalcanvas.StyleWarning))
	}
}
