package serviceauthority

import (
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"testing"
	"time"
)

func TestRustPairingTicketContract(t *testing.T) {
	fixture := readAuthorityContracts(t)
	root, err := PublicKey(fixture.Root)
	if err != nil {
		t.Fatal(err)
	}
	generation, err := VerifyGeneration(fixture.Pairing.Certificate, root)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(fixture.Now, 0)
	relay, err := VerifyTicket(fixture.Session.Ticket, generation, now)
	if err != nil {
		t.Fatal(err)
	}
	encoded := fixture.Pairing.Ticket
	pickup, err := VerifyPairingTicket(encoded, generation, now)
	if err != nil || pickup.TicketIdentity != relay.TicketIdentity || pickup.ExpiresAt-pickup.IssuedAt != TicketLifetime {
		t.Fatalf("pickup identity or lifetime mismatch: %v", err)
	}
	if _, err := VerifyTicket(encoded, generation, now); !errors.Is(err, ErrSignature) {
		t.Fatalf("pickup as relay ticket: %v", err)
	}
	if _, err := VerifyPairingTicket(fixture.Session.Ticket, generation, now); !errors.Is(err, ErrSignature) {
		t.Fatalf("relay as pickup ticket: %v", err)
	}
	if _, err := VerifyPairingTicket(fixture.NoncanonicalPairing, generation, now); !errors.Is(err, ErrFormat) {
		t.Fatalf("signed noncanonical CBOR: %v", err)
	}
	newer, err := VerifyGeneration(fixture.NextCertificate, root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyPairingTicket(encoded, newer, now); !errors.Is(err, ErrRollback) {
		t.Fatalf("previous generation with the same key: %v", err)
	}
	for _, test := range []struct {
		at   int64
		want error
	}{
		{fixture.Now - ClockSkew - 1, ErrExpired},
		{fixture.Now - ClockSkew, nil},
		{int64(pickup.ExpiresAt) - 1, nil},
		{int64(pickup.ExpiresAt), ErrExpired},
	} {
		if _, err := VerifyPairingTicket(encoded, generation, time.Unix(test.at, 0)); !errors.Is(err, test.want) {
			t.Errorf("at %d got %v, want %v", test.at, err, test.want)
		}
	}
}

func TestPairingTicketRejectsInvalidSignedClaims(t *testing.T) {
	key := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))
	const issued = DaySeconds
	generation := Generation{Issuer: [32]byte{1}, Number: 1, Key: [32]byte(key.Public().(ed25519.PublicKey)),
		NotBefore: issued, ExpiresAt: issued + TicketLifetime}
	identity := TicketIdentity{Issuer: generation.Issuer, KeyID: generation.Number, Account: [16]byte{1},
		Credential: [16]byte{2}, IssuedAt: issued, ExpiresAt: generation.ExpiresAt}
	fields := ticketFields{Format: ticketFormat, TicketIdentity: identity, Audience: pairingAudience}
	for _, test := range []struct {
		name   string
		change func(*ticketFields)
		want   error
	}{
		{"audience", func(v *ticketFields) { v.Audience = relayAudience }, ErrFormat},
		{"account", func(v *ticketFields) { v.Account = [16]byte{} }, ErrFormat},
		{"credential", func(v *ticketFields) { v.Credential = [16]byte{} }, ErrFormat},
		{"issuer", func(v *ticketFields) { v.Issuer[0]++ }, ErrRollback},
		{"invalid generation", func(v *ticketFields) { v.KeyID = 0 }, ErrFormat},
		{"lifetime", func(v *ticketFields) { v.ExpiresAt++ }, ErrFormat},
		{"before certificate", func(v *ticketFields) { v.IssuedAt--; v.ExpiresAt-- }, ErrExpired},
		{"after certificate", func(v *ticketFields) { v.IssuedAt++; v.ExpiresAt++ }, ErrExpired},
	} {
		wire := pairingTicketWire{ticketFields: fields}
		test.change(&wire.ticketFields)
		data, err := encoder.Marshal(wire)
		if err != nil {
			t.Fatal(err)
		}
		signature := ed25519.Sign(key, append([]byte(PairingTicketDomain), data...))
		encoded := base64.RawURLEncoding.EncodeToString(append(data, signature...))
		if _, err = VerifyPairingTicket(encoded, generation, time.Unix(issued, 0)); !errors.Is(err, test.want) {
			t.Errorf("%s got %v, want %v", test.name, err, test.want)
		}
	}
}
