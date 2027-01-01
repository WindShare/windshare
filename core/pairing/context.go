package pairing

import (
	"crypto/sha256"

	"github.com/windshare/windshare/core/networkendpoint"
)

const (
	contextDomain = "windshare/pairing/v1"

	// RFC 9382 orders identities by protocol role, independent of which
	// peer constructs the transcript. Pickup has no user identity to negotiate.
	ReceiverIdentity = contextDomain + "/receiver" // A
	SenderIdentity   = contextDomain + "/sender"   // B
)

// Context binds the public inputs shared by both parties. Only the slot
// travels to the service. The six secret digits belong to w derivation alone.
type Context struct {
	endpoint        networkendpoint.Pairing
	slot            Slot
	wSalt           [sha256.Size]byte
	confirmationAAD [sha256.Size]byte
}

func NewContext(service string, slot Slot) (Context, error) {
	if slot == (Slot{}) {
		return Context{}, ErrInvalidSlot
	}
	endpoint, err := networkendpoint.NormalizePairing(service)
	if err != nil {
		return Context{}, err
	}

	// The slot is exactly three ASCII bytes, leaving the entire suffix for
	// the canonical base. Hashing keeps even long mounts within the AAD limit.
	binding := slot.Digits() + endpoint.BaseURL
	return Context{
		endpoint:        endpoint,
		slot:            slot,
		wSalt:           sha256.Sum256([]byte(contextDomain + "/w\x00" + binding)),
		confirmationAAD: sha256.Sum256([]byte(contextDomain + "/confirmation\x00" + binding)),
	}, nil
}

func (c Context) Endpoint() networkendpoint.Pairing { return c.endpoint }
func (c Context) Slot() Slot                        { return c.slot }

// Value receivers give each attempt its own writable copy of the bytes.
func (c Context) WSalt() []byte           { return c.wSalt[:] }
func (c Context) ConfirmationAAD() []byte { return c.confirmationAAD[:] }
