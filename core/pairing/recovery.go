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
)

const (
	recoveryDomain       = contextDomain + "/recovery\x00"
	recoveryCounterBytes = 4
	RecoveryRequestBytes = recoveryCounterBytes + sha256.Size
)

// A lost WSP4 leaves the receiver with no ciphertext to authenticate.
// Bind the request to the confirmed transcript and a fresh request number.
func recoveryRequest(key, cB []byte, number uint32) []byte {
	counter := make([]byte, recoveryCounterBytes, RecoveryRequestBytes)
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
	if c == nil || len(request) != RecoveryRequestBytes {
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

// DeliveryRecovery owns the original session until WSP4 arrives or the
// caller closes the recovery window. It cannot start a new authentication.
type DeliveryRecovery struct{ state *recoveryState }

type recoveryState struct {
	mu     sync.Mutex
	proof  []byte
	keys   deliveryKeys
	issued uint32
}

func (DeliveryRecovery) Format(state fmt.State, _ rune) {
	_, _ = io.WriteString(state, "[pairing recovery]")
}

// BeginRecovery consumes the same attempt as Open, even for an invalid cB.
// After success, route any delayed original WSP4 to DeliveryRecovery.Open.
func (r DeliveryReceiver) BeginRecovery(cB []byte) (DeliveryRecovery, error) {
	keys, err := r.confirmSender(cB)
	if err != nil {
		return DeliveryRecovery{}, err
	}
	return DeliveryRecovery{&recoveryState{proof: bytes.Clone(cB), keys: keys}}, nil
}

// Request returns a fresh authenticated request for each retry, or nil
// once the handle is inactive or its request counter is exhausted.
func (r DeliveryRecovery) Request() []byte {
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

// Open accepts either a delayed original or its retransmission. The first
// frame consumes the keys even on failure, just as for an intact delivery.
func (r DeliveryRecovery) Open(payload []byte) (OpenedDelivery, error) {
	s := r.state
	if s == nil {
		return OpenedDelivery{}, ErrInactive
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.proof == nil {
		return OpenedDelivery{}, ErrInactive
	}
	defer s.retire()
	if !validDeliverySize(payload) || !bytes.Equal(s.proof, payload[:senderProofBytes]) {
		return OpenedDelivery{}, ErrInvalidDelivery
	}
	return s.keys.open(payload)
}

func (r DeliveryRecovery) Destroy() {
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
