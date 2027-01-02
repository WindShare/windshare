package engine

import (
	"context"

	"github.com/windshare/windshare/core/networkendpoint"
	"github.com/windshare/windshare/core/pairing"
	transport "github.com/windshare/windshare/engine/internal/pairing"
	"github.com/windshare/windshare/engine/internal/share"
)

type PairingMode = share.PairingMode
type PairingStatus = share.PairingStatus
type PairingPhase = share.PairingPhase
type DeliveryResult = share.DeliveryResult
type PairingProblem = share.PairingProblem

const (
	SinglePickup        = share.SinglePickup
	ReusablePickup      = share.ReusablePickup
	PairingRegistering  = share.PairingRegistering
	PairingActive       = share.PairingActive
	PairingConsumed     = share.PairingConsumed
	PairingConfirmed    = share.PairingConfirmed
	PairingUnconfirmed  = share.PairingUnconfirmed
	PairingExhausted    = share.PairingExhausted
	PairingExpired      = share.PairingExpired
	PairingClosed       = share.PairingClosed
	PairingFailed       = share.PairingFailed
	PairingLost         = share.PairingLost
	DeliveryConfirmed   = share.DeliveryConfirmed
	DeliveryUnconfirmed = share.DeliveryUnconfirmed
)

var (
	ErrPairingLoginRequired = transport.ErrLoginRequired
	ErrPairingService       = transport.ErrService
	ErrPairingUnavailable   = transport.ErrUnavailable
	ErrPairingDenied        = transport.ErrDenied
	ErrPairingBusy          = transport.ErrBusy
	ErrPairingLost          = transport.ErrLost
)

// ResolvePickup resolves a receiver's frontend base without sender credentials.
func (engine *Engine) ResolvePickup(ctx context.Context, frontend string) (networkendpoint.Pairing, error) {
	route, err := engine.pickups.Directory.Route(frontend)
	if err != nil {
		return networkendpoint.Pairing{}, err
	}
	return engine.pickups.Directory.Resolve(ctx, route)
}

type RepeatAccess string

const (
	RepeatWithAccount  RepeatAccess = "account"
	RepeatByDeployment RepeatAccess = "deployment"
)

type PickupEntry struct {
	PageURL      string
	RepeatAccess RepeatAccess
}

// The published frontend decides the admission policy. The account selection
// stays live, so signing in never requires publishing a new link.
func (current *ShareTask) PickupEntry() (PickupEntry, error) {
	route, err := current.pickups.Directory.Route(current.selection.Frontend)
	if err != nil {
		return PickupEntry{}, err
	}
	access := RepeatByDeployment
	if route.Pinned() {
		access = RepeatWithAccount
	}
	return PickupEntry{PageURL: route.PageURL, RepeatAccess: access}, nil
}

// PickupURL is the bookmarkable address to show next to an active code.
func (current *ShareTask) PickupURL() (string, error) {
	entry, err := current.PickupEntry()
	return entry.PageURL, err
}

// StartPairing returns once the generation is reserved, before network I/O
// completes. Observe Changes and PairingStatus for activation or failure.
func (current *ShareTask) StartPairing(mode PairingMode) (uint64, error) {
	source := transport.Source{Frontend: current.selection.Frontend, Relays: current.relayIntent}
	registration, err := current.pickups.Start(current.controller, source, mode)
	return registration.Generation(), err
}

// OpenPairing replaces the current code after local validation. The returned
// generation identifies this offer even if another request races the caller.
// Cancellation after activation does not stop the code or the share.
func (current *ShareTask) OpenPairing(ctx context.Context, mode PairingMode) (uint64, error) {
	source := transport.Source{Frontend: current.selection.Frontend, Relays: current.relayIntent}
	return current.pickups.Open(ctx, current.controller, source, mode)
}

func (current *ShareTask) PairingStatus() PairingStatus {
	return current.controller.PairingStatus()
}

func (current *ShareTask) PairingCode(generation uint64) (pairing.Code, error) {
	return current.controller.PairingCode(generation)
}

func (current *ShareTask) ClosePairing(generation uint64) {
	current.controller.ClosePairing(generation)
}
