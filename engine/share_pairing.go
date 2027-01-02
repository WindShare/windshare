package engine

import (
	"context"

	"github.com/windshare/windshare/core/pairing"
	transport "github.com/windshare/windshare/engine/internal/pairing"
	"github.com/windshare/windshare/engine/internal/share"
	"github.com/windshare/windshare/engine/relayprofile"
)

type PairingService = transport.Service
type PairingMode = share.PairingMode
type PairingStatus = share.PairingStatus
type PairingPhase = share.PairingPhase
type DeliveryResult = share.DeliveryResult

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
	ErrPairingService     = transport.ErrService
	ErrPairingUnavailable = transport.ErrUnavailable
	ErrPairingDenied      = transport.ErrDenied
	ErrPairingBusy        = transport.ErrBusy
	ErrPairingLost        = transport.ErrLost
)

func AnonymousPairingService(address string) (PairingService, error) {
	return transport.Anonymous(address)
}

func NativePairingService(profile relayprofile.Candidate) (PairingService, error) {
	return transport.Native(profile)
}

// OpenPairing replaces the current code after local validation. The returned
// generation identifies this offer even if another request races the caller.
// Cancellation after activation does not stop the code or the share.
func (current *ShareTask) OpenPairing(ctx context.Context, service PairingService, mode PairingMode) (uint64, error) {
	return current.pickups.Open(ctx, current.controller, service, mode)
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
