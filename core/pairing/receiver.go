package pairing

import (
	"errors"
	"fmt"
	"io"

	"github.com/windshare/windshare/core/pairing/internal/spake2"
)

var ErrInvalidResponse = errors.New("pairing: invalid sender response")

// Receiver owns a single pickup attempt. Copies share the same lifetime.
// Destroy only retires this stage, never the successor of a winning call.
type Receiver struct{ exchange spake2.Receiver }

// StartReceiver returns WSP1 and a fresh attempt. A pickup never needs
// the reusable password after the first message has been prepared.
func StartReceiver(ctx Context, code Code) ([]byte, Receiver, error) {
	password, err := derivePassword(ctx, code)
	if err != nil {
		return nil, Receiver{}, err
	}
	defer password.Destroy()
	return startReceiver(password)
}

func startReceiver(password spake2.Password) ([]byte, Receiver, error) {
	pA, exchange, err := password.Start()
	if err != nil {
		return nil, Receiver{}, err
	}
	return pA, Receiver{*exchange}, nil
}

// Initiate consumes WSP2 once, even on failure. Recheck pickup intent before
// sending WSP3 because a valid proof can consume a single-use offer.
func (r Receiver) Initiate(pB []byte) ([]byte, DeliveryReceiver, error) {
	cA, pending, err := r.exchange.Initiate(pB)
	switch {
	case errors.Is(err, spake2.ErrExchange):
		return nil, DeliveryReceiver{}, ErrInactive
	case errors.Is(err, spake2.ErrPeerPoint):
		return nil, DeliveryReceiver{}, ErrInvalidResponse
	case err != nil:
		return nil, DeliveryReceiver{}, err
	}
	return cA, DeliveryReceiver{*pending}, nil
}

func (r Receiver) Destroy() { r.exchange.Destroy() }

// DeliveryReceiver can authenticate the sender exactly once, either from
// WSP4 or from its separate recovery proof. Late callbacks return ErrInactive.
type DeliveryReceiver struct{ pending spake2.Pending }

// Open consumes the attempt even for a malformed WSP4. The caller may reuse
// the frame buffer on return. Opening alone never acknowledges delivery.
func (r DeliveryReceiver) Open(payload []byte) (OpenedDelivery, error) {
	if !validDeliverySize(payload) {
		if !r.pending.Destroy() {
			return OpenedDelivery{}, ErrInactive
		}
		return OpenedDelivery{}, ErrInvalidDelivery
	}
	keys, err := r.confirmSender(payload[:senderProofBytes])
	if err != nil {
		return OpenedDelivery{}, err
	}
	return keys.open(payload)
}

func (r DeliveryReceiver) confirmSender(cB []byte) (deliveryKeys, error) {
	shared, err := r.pending.Confirm(cB)
	switch {
	case errors.Is(err, spake2.ErrExchange):
		return deliveryKeys{}, ErrInactive
	case errors.Is(err, spake2.ErrConfirmation):
		return deliveryKeys{}, ErrAuthentication
	case err != nil:
		return deliveryKeys{}, err
	}
	return deriveDeliveryKeys(shared.TakeBytes(), cB)
}

func (r DeliveryReceiver) Destroy() { r.pending.Destroy() }

func (Receiver) Format(state fmt.State, _ rune) {
	_, _ = io.WriteString(state, "[pairing receiver]")
}

func (DeliveryReceiver) Format(state fmt.State, _ rune) {
	_, _ = io.WriteString(state, "[pairing delivery receiver]")
}
