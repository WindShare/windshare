// Package pairing defines credentials and authenticated capability delivery
// for online pickup, independent of lease lifetime, sender policy and transport.
package pairing

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"math/big"
)

const (
	slotDigits   = 3
	secretDigits = 6
	codeDigits   = slotDigits + secretDigits
	groupDigits  = 3
	secretCount  = 1_000_000
)

var (
	ErrInvalidSlot = errors.New("invalid pairing slot")
	ErrInvalidCode = errors.New("invalid pairing code")
)

// Slot is the only public routing component. Its wire spelling is fixed width.
type Slot struct{ digits string }

type Secret struct{ digits string }

type Code struct {
	slot   Slot
	secret Secret
}

func ParseSlot(raw string) (Slot, error) {
	if len(raw) != slotDigits {
		return Slot{}, ErrInvalidSlot
	}
	for i := range len(raw) {
		if raw[i] < '0' || raw[i] > '9' {
			return Slot{}, ErrInvalidSlot
		}
	}
	return Slot{digits: raw}, nil
}

// NewCode pairs an assigned slot with a fresh, uniformly sampled local secret.
func NewCode(slot Slot) (Code, error) {
	return newCode(slot, rand.Reader)
}

func newCode(slot Slot, random io.Reader) (Code, error) {
	if slot == (Slot{}) {
		return Code{}, ErrInvalidSlot
	}
	n, err := rand.Int(random, big.NewInt(secretCount))
	if err != nil {
		return Code{}, fmt.Errorf("generate pairing secret: %w", err)
	}
	return Code{slot: slot, secret: Secret{digits: fmt.Sprintf("%0*d", secretDigits, n)}}, nil
}

func ParseCode(raw string) (Code, error) {
	var digits [codeDigits]byte
	count := 0
	for i := range len(raw) {
		b := raw[i]
		if b == ' ' || b == '-' {
			continue
		}
		if b < '0' || b > '9' || count == len(digits) {
			return Code{}, ErrInvalidCode
		}
		digits[count] = b
		count++
	}
	if count != len(digits) {
		return Code{}, ErrInvalidCode
	}
	return Code{
		slot:   Slot{digits: string(digits[:slotDigits])},
		secret: Secret{digits: string(digits[slotDigits:])},
	}, nil
}

func (c Code) Slot() Slot       { return c.slot }
func (c Code) Secret() Secret   { return c.secret }
func (s Slot) Digits() string   { return s.digits }
func (s Secret) Digits() string { return s.digits }
func (c Code) Digits() string   { return c.slot.digits + c.secret.digits }

func (c Code) Display() string {
	if c == (Code{}) {
		return ""
	}
	return c.slot.digits + " " + c.secret.digits[:groupDigits] + " " + c.secret.digits[groupDigits:]
}

// A String method alone would still expose the digits through %#v.
func (Secret) Format(state fmt.State, _ rune) { _, _ = io.WriteString(state, "[pairing secret]") }
func (Code) Format(state fmt.State, _ rune)   { _, _ = io.WriteString(state, "[pairing code]") }
