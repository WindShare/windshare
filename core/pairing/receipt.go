package pairing

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"fmt"
	"io"
	"sync"

	"github.com/windshare/windshare/core/link"
)

const receiptDomain = contextDomain + "/receipt\x00"

// WSP5 authenticates the exact WSP4 payload, including cB and the GCM
// envelope. Routing identifiers supplied by the service are not evidence.
func receiptMAC(key, payload []byte) []byte {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(receiptDomain))
	_, _ = mac.Write(payload)
	return mac.Sum(nil)
}

// Only the first authenticated receipt can advance the sender's attempt.
// Invalid input must not evict a delivery that is still recoverable.
func (d sealedDelivery) confirmReceipt(receipt []byte) bool {
	c := d.state
	if c == nil || len(receipt) != sha256.Size {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.phase != awaitingReceipt {
		return false
	}
	expected := receiptMAC(c.keys.receipt, c.payload)
	defer clear(expected)
	if !hmac.Equal(receipt, expected) {
		return false
	}
	c.retire()
	return true
}

type openedDelivery struct{ state *handoff }

type handoff struct {
	mu         sync.Mutex
	capability link.Link
	payload    []byte
	receiptKey []byte
	tag        []byte
}

func (openedDelivery) Format(state fmt.State, _ rune) {
	_, _ = io.WriteString(state, "[pairing handoff]")
}

// adopt must synchronously retain the authority for independent JOIN retries
// before returning true. Never call application code under the protocol lock.
// Cancellation during adoption can suppress WSP5 but cannot revoke ownership.
func (d openedDelivery) accept(adopt func(link.Link) bool) (accepted bool) {
	h := d.state
	if h == nil || adopt == nil {
		return false
	}
	h.mu.Lock()
	capability := h.capability
	h.capability = link.Link{}
	h.mu.Unlock()
	if capability.ReadSecret == nil {
		return false
	}
	defer func() {
		if !accepted {
			discardCapability(capability)
			d.destroy()
		}
	}()
	if !adopt(capability) {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.receiptKey != nil {
		h.tag = receiptMAC(h.receiptKey, h.payload)
		clear(h.receiptKey)
		h.receiptKey = nil
	}
	return true
}

func (d openedDelivery) receipt() []byte {
	if d.state == nil {
		return nil
	}
	d.state.mu.Lock()
	defer d.state.mu.Unlock()
	return bytes.Clone(d.state.tag)
}

// Replayed WSP4 must never trigger a second handoff or acknowledge a
// different frame. Each network write can dispose its own copy.
func (d openedDelivery) replayReceipt(payload []byte) []byte {
	h := d.state
	if h == nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if !bytes.Equal(h.payload, payload) {
		return nil
	}
	return bytes.Clone(h.tag)
}

func (d openedDelivery) destroy() {
	h := d.state
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	discardCapability(h.capability)
	h.capability = link.Link{}
	clear(h.receiptKey)
	clear(h.payload)
	clear(h.tag)
	h.receiptKey, h.payload, h.tag = nil, nil, nil
}

func discardCapability(capability link.Link) {
	clear(capability.ReadSecret)
	clear(capability.PKHash)
	clear(capability.Relays)
	clear(capability.NodeAliases)
}
