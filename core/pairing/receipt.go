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

// Confirm returns true only for the first valid WSP5 and retires recovery.
// Invalid input must not evict a delivery that is still recoverable.
func (d PendingReceipt) Confirm(receipt []byte) bool {
	c := d.state
	if c == nil || len(receipt) != sha256.Size {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.payload == nil {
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

// OpenedDelivery allows one application handoff. Copies share the decision
// and can acknowledge exact retransmissions until Destroy.
type OpenedDelivery struct{ state *handoff }

type handoff struct {
	mu         sync.Mutex
	capability link.Link
	payload    []byte
	receiptKey []byte
	tag        []byte
}

func (OpenedDelivery) Format(state fmt.State, _ rune) {
	_, _ = io.WriteString(state, "[pairing handoff]")
}

// Accept calls adopt at most once, outside the protocol lock. It must check
// pickup intent and retain the capability for independent JOIN retries before
// returning true. A nil or rejecting callback forfeits the capability.
// Destroy during adoption can suppress WSP5 but cannot revoke a true result.
func (d OpenedDelivery) Accept(adopt func(link.Link) bool) (accepted bool) {
	h := d.state
	if h == nil {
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
			d.Destroy()
		}
	}()
	if adopt == nil || !adopt(capability) {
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

// Receipt returns an independent WSP5, or nil before acceptance or after
// disposal. JOIN can proceed without waiting for the receipt to be sent.
func (d OpenedDelivery) Receipt() []byte {
	if d.state == nil {
		return nil
	}
	d.state.mu.Lock()
	defer d.state.mu.Unlock()
	return bytes.Clone(d.state.tag)
}

// ReplayReceipt returns a copy of WSP5 only for the exact accepted WSP4.
func (d OpenedDelivery) ReplayReceipt(payload []byte) []byte {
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

func (d OpenedDelivery) Destroy() {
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
