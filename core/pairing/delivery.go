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
	"sync/atomic"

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

// PreparedDelivery holds both copies so the offer owner can commit under
// its lifecycle lock without encoding, allocating or copying a frame.
type PreparedDelivery struct {
	ready *atomic.Pointer[preparedPayload]
}

type preparedPayload struct {
	wire  []byte
	cache *deliveryCache
}

// PendingReceipt owns recovery and confirmation for one committed WSP4.
// The offer owner must gate retransmission on the same live offer and
// destroy this handle when the recovery window closes.
type PendingReceipt struct{ state *deliveryCache }

type deliveryCache struct {
	mu           sync.Mutex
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

func (PreparedDelivery) Format(state fmt.State, _ rune) {
	_, _ = io.WriteString(state, "[pairing delivery]")
}

func (PendingReceipt) Format(state fmt.State, _ rune) {
	_, _ = io.WriteString(state, "[pairing pending receipt]")
}

// Prepare consumes the attempt even on local failure and borrows the
// capability only for this call. Run it outside the share lifecycle lock.
// No delivery bytes are available until Commit.
func (a AuthenticatedAttempt) Prepare(capability link.Link) (PreparedDelivery, error) {
	cB, ke := a.take()
	if ke == nil {
		return PreparedDelivery{}, ErrInactive
	}
	defer clear(cB)
	defer clear(ke)

	plain, err := capability.EncodePortable()
	if err != nil {
		return PreparedDelivery{}, err
	}
	defer clear(plain)
	keys, err := deriveDeliveryKeys(ke, cB)
	if err != nil {
		return PreparedDelivery{}, err
	}
	aead, err := keys.takeCipher()
	if err != nil {
		keys.destroy()
		return PreparedDelivery{}, err
	}
	payload := make([]byte, senderProofBytes, deliveryOverhead+len(plain))
	copy(payload, cB)
	payload = aead.Seal(payload, nil, plain, cB)
	ready := new(atomic.Pointer[preparedPayload])
	ready.Store(&preparedPayload{
		wire:  bytes.Clone(payload),
		cache: &deliveryCache{payload: payload, keys: keys.continuationKeys},
	})
	return PreparedDelivery{ready}, nil
}

func (d PreparedDelivery) take() *preparedPayload {
	if d.ready == nil {
		return nil
	}
	return d.ready.Swap(nil)
}

// Commit releases WSP4 once for this attempt. The caller must check the
// share, generation, lease and deadline and consume any single-use offer
// in the same critical section. Even a failed write requires recovery.
func (d PreparedDelivery) Commit() ([]byte, PendingReceipt, error) {
	p := d.take()
	if p == nil {
		return nil, PendingReceipt{}, ErrInactive
	}
	return p.wire, PendingReceipt{p.cache}, nil
}

func (d PreparedDelivery) Destroy() {
	if p := d.take(); p != nil {
		clear(p.wire)
		p.cache.retire()
	}
}

func (d PendingReceipt) Destroy() {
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
