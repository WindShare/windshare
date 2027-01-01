// Package wire defines the client side of the pairing service protocol.
// Each binary WebSocket message is exactly one versioned frame. Distinct
// opcodes for the four directions keep sender credentials off /join.
//
// A sender multiplexes leases on /sender. Match each control reply to
// its request on that socket. Register reserves a slot for local preparation;
// only Live in response to Activate makes it routable. Renew and Resume
// refresh a short lease without restarting the original pickup window.
//
// Each /join socket opens with Join (WSP1) or Rejoin (recovery only).
// Answer carries the attempt ID with WSP2. Before Prove (WSP3), disconnect
// cancels the attempt. After Prove, retain that ID and the original exchange:
// authenticate RecoveryProof before Recover, or replay an existing receipt.
// Only the sender validates proofs and confirms delivery.
package wire

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	"github.com/windshare/windshare/core/pairing"
)

const (
	version      = 1
	headerBytes  = 2
	slotBytes    = 3
	tokenBytes   = 32
	attemptBytes = 16
	leaseBytes   = slotBytes + tokenBytes
	routeBytes   = leaseBytes + attemptBytes
	pointBytes   = 32
	tagBytes     = 32
	requestBytes = 4

	// Apply these limits to the reassembled message before decoding.
	MaxSenderCommand = headerBytes + routeBytes + pairing.MaxDeliveryBytes
	MaxSenderEvent   = headerBytes + routeBytes + pairing.RecoveryRequestBytes
	MaxJoinCommand   = headerBytes + pairing.RecoveryRequestBytes
	MaxJoinEvent     = headerBytes + pairing.MaxDeliveryBytes
)

var ErrFrame = errors.New("pairing: invalid service frame")

// A lease belongs to a single registration, including across reconnects.
// Only a Reserved event can mint one. The slot alone never authorizes writes.
type Lease struct {
	slot  pairing.Slot
	token [tokenBytes]byte
}

func (l Lease) Slot() pairing.Slot       { return l.slot }
func (Lease) Format(s fmt.State, _ rune) { _, _ = io.WriteString(s, "[pairing lease]") }

// AttemptID is public routing information, never proof of receipt or recovery.
type AttemptID [attemptBytes]byte

type Route struct {
	Lease   Lease
	Attempt AttemptID
}

func (Route) Format(s fmt.State, _ rune)   { _, _ = io.WriteString(s, "[pairing route]") }
func (Route) MarshalJSON() ([]byte, error) { return []byte("null"), nil }

// Events may outlive the reader's buffer. Only validated, bounded payloads
// are copied, and generic logging must never include their bytes.
type opaque struct{}

func (opaque) Format(s fmt.State, _ rune)   { _, _ = io.WriteString(s, "[pairing frame]") }
func (opaque) MarshalJSON() ([]byte, error) { return []byte("null"), nil }

func frame(kind byte, body []byte) []byte {
	return append([]byte{version, kind}, body...)
}

func readLease(body []byte) (Lease, error) {
	if len(body) != leaseBytes {
		return Lease{}, ErrFrame
	}
	slot, err := pairing.ParseSlot(string(body[:slotBytes]))
	token := [tokenBytes]byte(body[slotBytes:])
	if err != nil || token == [tokenBytes]byte{} {
		return Lease{}, ErrFrame
	}
	return Lease{slot, token}, nil
}

func (l Lease) appendTo(dst []byte) []byte {
	dst = append(dst, l.slot.Digits()...)
	return append(dst, l.token[:]...)
}

func validRequest(body []byte) bool {
	return len(body) == pairing.RecoveryRequestBytes && binary.BigEndian.Uint32(body) != 0
}

func validDelivery(body []byte) bool {
	return len(body) >= pairing.MinDeliveryBytes && len(body) <= pairing.MaxDeliveryBytes
}

// Refusal intentionally hides whether a slot or attempt exists.
type Refusal byte

const (
	Unavailable Refusal = 1
	Busy        Refusal = 2
	RateLimited Refusal = 3
)

func (r Refusal) valid() bool { return r >= Unavailable && r <= RateLimited }
