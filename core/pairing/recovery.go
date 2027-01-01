package pairing

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"sync"

	"github.com/windshare/windshare/core/pairing/internal/spake2"
)

const (
	recoveryDomain       = contextDomain + "/recovery\x00"
	recoveryCounterBytes = 4
	recoveryRequestBytes = recoveryCounterBytes + sha256.Size
)

// A lost WSP4 leaves the receiver with no ciphertext to authenticate.
// Bind the request to the confirmed transcript and a fresh request number.
func recoveryRequest(key, cB []byte, number uint32) []byte {
	counter := make([]byte, recoveryCounterBytes, recoveryRequestBytes)
	binary.BigEndian.PutUint32(counter, number)
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(recoveryDomain))
	_, _ = mac.Write(cB)
	_, _ = mac.Write(counter)
	return mac.Sum(counter)
}

// RecoveryProof returns a copy of cB alone, or nil after retirement.
// The receiver needs it to authenticate a request if all of WSP4 was lost.
func (d PendingReceipt) RecoveryProof() []byte {
	c := d.state
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.payload == nil {
		return nil
	}
	return bytes.Clone(c.payload[:senderProofBytes])
}

// Recover returns an independent copy of the committed WSP4 only for a
// fresh, authenticated request. Invalid or stale requests return nil.
func (d PendingReceipt) Recover(request []byte) []byte {
	c := d.state
	if c == nil || len(request) != recoveryRequestBytes {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	number := binary.BigEndian.Uint32(request)
	if c.payload == nil || number <= c.lastRecovery {
		return nil
	}
	expected := recoveryRequest(c.keys.recovery, c.payload[:senderProofBytes], number)
	defer clear(expected)
	if !hmac.Equal(request, expected) {
		return nil
	}
	// Requests can be lost too. Permit gaps, but never let an unauthenticated
	// counter advance the session or a recorded request amplify traffic.
	c.lastRecovery = number
	return bytes.Clone(c.payload)
}

type deliveryRecovery struct{ state *recoveryState }

type recoveryState struct {
	mu     sync.Mutex
	proof  []byte
	keys   deliveryKeys
	issued uint32
}

func (deliveryRecovery) Format(state fmt.State, _ rune) {
	_, _ = io.WriteString(state, "[pairing recovery]")
}

func beginRecovery(pending *spake2.Pending, cB []byte) (deliveryRecovery, error) {
	keys, err := confirmSender(pending, cB)
	if err != nil {
		return deliveryRecovery{}, err
	}
	return deliveryRecovery{&recoveryState{proof: bytes.Clone(cB), keys: keys}}, nil
}

func (r deliveryRecovery) request() []byte {
	s := r.state
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.proof == nil || s.issued == math.MaxUint32 {
		return nil
	}
	s.issued++
	return recoveryRequest(s.keys.recovery, s.proof, s.issued)
}

// A delayed original and an authenticated retransmission are interchangeable.
// Consume the keys once even on failure, just like the intact delivery path.
func (r deliveryRecovery) open(payload []byte) (openedDelivery, error) {
	s := r.state
	if s == nil {
		return openedDelivery{}, errDelivery
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	defer s.retire()
	if !validDeliverySize(payload) || !bytes.Equal(s.proof, payload[:senderProofBytes]) {
		return openedDelivery{}, errDelivery
	}
	return s.keys.open(payload)
}

func (r deliveryRecovery) destroy() {
	s := r.state
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.retire()
}

func (s *recoveryState) retire() {
	clear(s.proof)
	s.proof = nil
	s.keys.destroy()
}
