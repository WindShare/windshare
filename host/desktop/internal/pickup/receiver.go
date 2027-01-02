package pickup

import (
	"errors"

	"github.com/windshare/windshare/engine"
)

type Entry string

const (
	Configured Entry = "configured"
	Official   Entry = "official"
)

type Claim struct {
	Code  string `json:"code"`
	Entry Entry  `json:"entry"`
}

// Only stable categories can reach the shared model. Discovery and socket
// errors can carry details about the remote endpoint or its response.
func FailureCode(err error) string {
	switch {
	case errors.Is(err, engine.ErrPickupRefused):
		return "pickup_refused"
	case errors.Is(err, engine.ErrPickupUncertain):
		return "pickup_uncertain"
	case errors.Is(err, engine.ErrPairingService):
		return "pickup_unsupported"
	case errors.Is(err, engine.ErrPairingBusy):
		return "pickup_busy"
	default:
		return "pickup_unavailable"
	}
}
