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

type deliveryPhase uint8

const (
	deliveryRetired deliveryPhase = iota
	deliveryPrepared
	awaitingReceipt
)

type deliveryCache struct {
	mu           sync.Mutex
	phase        deliveryPhase
	payload      []byte
	keys         continuationKeys
	lastRecovery uint32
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
	keys, err := deriveDeliveryKeys(shared.TakeBytes(), cB)
	if err != nil {
		return sealedDelivery{}, err
	}
	aead, err := keys.takeCipher()
	if err != nil {
		keys.destroy()
		return sealedDelivery{}, err
	}
	payload := make([]byte, senderProofBytes, deliveryOverhead+len(plain))
	copy(payload, cB)
	payload = aead.Seal(payload, nil, plain, cB)
	return sealedDelivery{&deliveryCache{
		phase: deliveryPrepared, payload: payload, keys: keys.continuationKeys,
	}}, nil
}

// The offer owner releases WSP4 once at commit, before doing any I/O.
// Even a failed first write must go through authenticated recovery.
func (d sealedDelivery) releaseInitial() []byte {
	c := d.state
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.phase != deliveryPrepared {
		return nil
	}
	c.phase = awaitingReceipt
	return bytes.Clone(c.payload)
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
	c.phase = deliveryRetired
	clear(c.payload)
	c.payload = nil
	c.keys.destroy()
}

func validDeliverySize(payload []byte) bool {
	return len(payload) > deliveryOverhead && len(payload) <= maxDeliveryBytes
}

func openDelivery(pending *spake2.Pending, payload []byte) (openedDelivery, error) {
	if !validDeliverySize(payload) {
		pending.Destroy()
		return openedDelivery{}, errDelivery
	}
	keys, err := confirmSender(pending, payload[:senderProofBytes])
	if err != nil {
		return openedDelivery{}, err
	}
	return keys.open(payload)
}

func confirmSender(pending *spake2.Pending, cB []byte) (deliveryKeys, error) {
	shared, err := pending.Confirm(cB)
	if err != nil {
		return deliveryKeys{}, err
	}
	return deriveDeliveryKeys(shared.TakeBytes(), cB)
}

// Both paths supply the original WSP4 with its already verified cB.
// Only the receipt key may outlive decryption, and only on success.
func (keys *deliveryKeys) open(payload []byte) (openedDelivery, error) {
	defer keys.destroy()
	aead, err := keys.takeCipher()
	if err != nil {
		return openedDelivery{}, err
	}
	capability, err := decryptCapability(aead, payload[:senderProofBytes], payload[senderProofBytes:])
	if err != nil {
		return openedDelivery{}, errDelivery
	}
	h := &handoff{
		capability: capability, receiptKey: keys.receipt, payload: bytes.Clone(payload),
	}
	keys.receipt = nil
	return openedDelivery{h}, nil
}

func decryptCapability(aead cipher.AEAD, cB, ciphertext []byte) (link.Link, error) {
	plain, err := aead.Open(nil, nil, ciphertext, cB)
	if err != nil {
		return link.Link{}, errDelivery
	}
	defer clear(plain)
	return link.DecodePortable(plain)
}

// Keep erasable key bytes during recovery. Go's expanded AES cipher has
// no explicit erasure API, so construct it only when the frame is available.
type deliveryKeys struct {
	encryption []byte
	continuationKeys
}

func (k *deliveryKeys) destroy() {
	clear(k.encryption)
	k.encryption = nil
	k.continuationKeys.destroy()
}

func (k *deliveryKeys) takeCipher() (cipher.AEAD, error) {
	block, err := aes.NewCipher(k.encryption)
	clear(k.encryption)
	k.encryption = nil
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

// The verified cB binds the transcript and the service/slot confirmation
// AAD. Both peers already have it, including on recovery before retransmission.
// Never accept a second, independently supplied routing ID as this binding.
func deriveDeliveryKeys(ke, cB []byte) (deliveryKeys, error) {
	defer clear(ke)
	if len(ke) != sha256.Size/2 || len(cB) != senderProofBytes {
		return deliveryKeys{}, errDelivery
	}
	// Fixed, non-overlapping outputs in delivery, receipt, recovery order.
	material, err := hkdf.Key(sha256.New, ke, cB, deliveryDomain, materialBytes)
	if err != nil {
		return deliveryKeys{}, err
	}
	return deliveryKeys{
		encryption: material[:aesKeyBytes:aesKeyBytes],
		receipt:    material[aesKeyBytes:receiptEnd:receiptEnd],
		recovery:   material[receiptEnd:],
	}, nil
}
