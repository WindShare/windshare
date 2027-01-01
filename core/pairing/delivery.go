package pairing

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/windshare/windshare/core/link"
	"github.com/windshare/windshare/core/pairing/internal/spake2"
)

const (
	// WSP4 carries cB || nonce || encrypted portable capability || GCM tag.
	// The transport owns the frame type and length.
	senderProofBytes = sha256.Size
	gcmNonceBytes    = 12
	gcmTagBytes      = 16
	deliveryOverhead = senderProofBytes + gcmNonceBytes + gcmTagBytes
	maxDeliveryBytes = deliveryOverhead + link.MaximumPortableBytes

	deliveryDomain = contextDomain + "/delivery"
	aesKeyBytes    = 32
	receiptEnd     = aesKeyBytes + sha256.Size
	materialBytes  = receiptEnd + sha256.Size
)

var errDelivery = errors.New("pairing: invalid capability delivery")

// A prepared payload has no authority to send itself. The offer owner must
// commit the authenticated attempt before releasing bytes to the transport.
// Copies share the same cache so a late callback cannot revive a closed offer.
type sealedDelivery struct{ state *deliveryCache }

type deliveryCache struct {
	mu      sync.Mutex
	payload []byte
	keys    continuationKeys
}

// Key lifetimes are serialized by their owner. In particular, confirming
// delivery retires the recovery key and cached ciphertext atomically.
type continuationKeys struct {
	receipt, recovery []byte
}

func (k *continuationKeys) destroy() {
	clear(k.receipt)
	clear(k.recovery)
	*k = continuationKeys{}
}

func (continuationKeys) Format(state fmt.State, _ rune) {
	_, _ = io.WriteString(state, "[pairing keys]")
}

func (sealedDelivery) Format(state fmt.State, _ rune) {
	_, _ = io.WriteString(state, "[pairing delivery]")
}

func prepareDelivery(response *spake2.Response, cA []byte, capability link.Link) (sealedDelivery, error) {
	cB, shared, err := response.Confirm(cA)
	if err != nil {
		return sealedDelivery{}, err
	}
	defer clear(cB)
	defer shared.Destroy()

	plain, err := capability.EncodePortable()
	if err != nil {
		return sealedDelivery{}, err
	}
	defer clear(plain)
	aead, keys, err := deliveryCipher(shared.TakeBytes(), cB)
	if err != nil {
		return sealedDelivery{}, err
	}
	payload := make([]byte, senderProofBytes, deliveryOverhead+len(plain))
	copy(payload, cB)
	payload = aead.Seal(payload, nil, plain, cB)
	return sealedDelivery{&deliveryCache{payload: payload, keys: keys}}, nil
}

// Each authorized write gets a disposable copy. Recovery must replay the
// exact same payload even if the original capability has since been cleared.
func (d sealedDelivery) payload() []byte {
	if d.state == nil {
		return nil
	}
	d.state.mu.Lock()
	defer d.state.mu.Unlock()
	return bytes.Clone(d.state.payload)
}

func (d sealedDelivery) destroy() {
	if d.state == nil {
		return
	}
	d.state.mu.Lock()
	defer d.state.mu.Unlock()
	d.state.retire()
}

func (c *deliveryCache) retire() {
	clear(c.payload)
	c.payload = nil
	c.keys.destroy()
}

func openDelivery(pending *spake2.Pending, payload []byte) (openedDelivery, error) {
	if len(payload) <= deliveryOverhead || len(payload) > maxDeliveryBytes {
		pending.Destroy()
		return openedDelivery{}, errDelivery
	}
	cB := payload[:senderProofBytes]
	shared, err := pending.Confirm(cB)
	if err != nil {
		return openedDelivery{}, err
	}
	aead, keys, err := deliveryCipher(shared.TakeBytes(), cB)
	if err != nil {
		return openedDelivery{}, err
	}
	capability, err := decryptCapability(aead, cB, payload[senderProofBytes:])
	if err != nil {
		keys.destroy()
		return openedDelivery{}, errDelivery
	}
	// Recovery authorizes retransmission only until we have a valid WSP4.
	clear(keys.recovery)
	return openedDelivery{&handoff{
		capability: capability, receiptKey: keys.receipt, payload: bytes.Clone(payload),
	}}, nil
}

func decryptCapability(aead cipher.AEAD, cB, ciphertext []byte) (link.Link, error) {
	plain, err := aead.Open(nil, nil, ciphertext, cB)
	if err != nil {
		return link.Link{}, errDelivery
	}
	defer clear(plain)
	return link.DecodePortable(plain)
}

// The verified cB binds the transcript and the service/slot confirmation
// AAD. Both peers already have it, including on recovery before retransmission.
// Never accept a second, independently supplied routing ID as this binding.
func deliveryCipher(ke, cB []byte) (cipher.AEAD, continuationKeys, error) {
	defer clear(ke)
	if len(ke) != sha256.Size/2 || len(cB) != senderProofBytes {
		return nil, continuationKeys{}, errDelivery
	}
	// Fixed, non-overlapping outputs in delivery, receipt, recovery order.
	material, err := hkdf.Key(sha256.New, ke, cB, deliveryDomain, materialBytes)
	if err != nil {
		return nil, continuationKeys{}, err
	}
	block, err := aes.NewCipher(material[:aesKeyBytes])
	if err != nil {
		clear(material)
		return nil, continuationKeys{}, err
	}
	aead, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		clear(material)
		return nil, continuationKeys{}, err
	}
	clear(material[:aesKeyBytes])
	return aead, continuationKeys{
		receipt:  material[aesKeyBytes:receiptEnd:receiptEnd],
		recovery: material[receiptEnd:],
	}, nil
}
