package serviceauthority

import "time"

type Entitlement struct {
	Version                  uint64 `json:"version"`
	Day                      uint64 `json:"day"`
	ValidUntil               uint64 `json:"valid_until"`
	RemainingBytes           uint64 `json:"remaining_bytes"`
	RemainingPrioritySeconds uint64 `json:"remaining_priority_seconds"`
}

type Allowance string

const (
	AllowanceAvailable     Allowance = "available"
	AllowancePrioritySpent Allowance = "priority_spent"
	AllowanceSpent         Allowance = "spent"
	AllowanceStale         Allowance = "stale"
)

func (value Entitlement) Allowance(now time.Time) Allowance {
	if now.Unix() < 0 || uint64(now.Unix())/DaySeconds != value.Day || uint64(now.Unix()) >= value.ValidUntil {
		return AllowanceStale
	}
	if value.RemainingBytes == 0 {
		return AllowanceSpent
	}
	if value.RemainingPrioritySeconds == 0 {
		return AllowancePrioritySpent
	}
	return AllowanceAvailable
}

func (value Entitlement) ValidSnapshot(issued uint64) bool {
	return value.Version > 0 && value.RemainingPrioritySeconds <= DaySeconds && issued <= MaximumCounter && value.Day == issued/DaySeconds &&
		value.ValidUntil > issued && value.ValidUntil <= issued+EntitlementLifetime &&
		value.ValidUntil <= (value.Day+1)*DaySeconds
}

func (value Entitlement) supersedes(previous Entitlement) bool {
	if value.Day != previous.Day {
		return value.Day > previous.Day
	}
	if value.Version != previous.Version {
		return value.Version > previous.Version
	}
	return value.ValidUntil > previous.ValidUntil
}

func Advance(previous, next Entitlement) Entitlement {
	if next.supersedes(previous) {
		return next
	}
	return previous
}

func (value Entitlement) ResetAt() time.Time {
	if value.Version == 0 {
		return time.Time{}
	}
	return time.Unix(int64((value.Day+1)*DaySeconds), 0).UTC()
}

type TicketIdentity struct {
	Issuer     [32]byte
	KeyID      uint64
	Account    [16]byte
	Credential [16]byte
	IssuedAt   uint64
	ExpiresAt  uint64
}

type Ticket struct {
	TicketIdentity
	Entitlement Entitlement
}

// PairingTicket only authorizes pickup admission. It cannot establish relay quota.
type PairingTicket struct {
	TicketIdentity
}

const (
	ticketFormat    = 1
	relayAudience   = "official"
	pairingAudience = "pairing"
)

type entitlementWire struct {
	_                        struct{} `cbor:",toarray"`
	Version                  uint64
	Day                      uint64
	ValidUntil               uint64
	RemainingBytes           uint64
	RemainingPrioritySeconds uint64
}
type ticketFields struct {
	Format uint64
	TicketIdentity
	Audience string
}

type ticketWire struct {
	_ struct{} `cbor:",toarray"`
	ticketFields
	Entitlement entitlementWire
}

type pairingTicketWire struct {
	_ struct{} `cbor:",toarray"`
	ticketFields
}

func VerifyTicket(encoded string, generation Generation, now time.Time) (Ticket, error) {
	payload, err := VerifySigned(TicketDomain, encoded, generation.Key, MaximumTicketBytes)
	if err != nil {
		return Ticket{}, err
	}
	var wire ticketWire
	if decodeCanonical(payload, &wire) != nil || wire.Audience != relayAudience {
		return Ticket{}, ErrFormat
	}
	if err := wire.validate(generation, now); err != nil {
		return Ticket{}, err
	}
	snapshot := wire.Entitlement
	entitlement := Entitlement{snapshot.Version, snapshot.Day, snapshot.ValidUntil, snapshot.RemainingBytes, snapshot.RemainingPrioritySeconds}
	if !entitlement.ValidSnapshot(wire.IssuedAt) {
		return Ticket{}, ErrFormat
	}
	return Ticket{TicketIdentity: wire.TicketIdentity, Entitlement: entitlement}, nil
}

func VerifyPairingTicket(encoded string, generation Generation, now time.Time) (PairingTicket, error) {
	payload, err := VerifySigned(PairingTicketDomain, encoded, generation.Key, MaximumTicketBytes)
	if err != nil {
		return PairingTicket{}, err
	}
	var wire pairingTicketWire
	if decodeCanonical(payload, &wire) != nil || wire.Audience != pairingAudience {
		return PairingTicket{}, ErrFormat
	}
	if err := wire.validate(generation, now); err != nil {
		return PairingTicket{}, err
	}
	return PairingTicket{TicketIdentity: wire.TicketIdentity}, nil
}

func (ticket ticketFields) validate(generation Generation, now time.Time) error {
	if ticket.Format != ticketFormat || ticket.Issuer == [32]byte{} || ticket.KeyID == 0 || ticket.KeyID > MaximumCounter ||
		ticket.Account == [16]byte{} || ticket.Credential == [16]byte{} ||
		ticket.ExpiresAt <= ticket.IssuedAt || ticket.ExpiresAt-ticket.IssuedAt > TicketLifetime {
		return ErrFormat
	}
	if ticket.Issuer != generation.Issuer || ticket.KeyID != generation.Number {
		return ErrRollback
	}
	if !generation.Usable(now) || uint64(now.Unix())+ClockSkew < ticket.IssuedAt ||
		uint64(now.Unix()) >= ticket.ExpiresAt || ticket.IssuedAt < generation.NotBefore ||
		ticket.ExpiresAt > generation.ExpiresAt {
		return ErrExpired
	}
	return nil
}
