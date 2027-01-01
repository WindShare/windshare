package pairing

import (
	"bytes"
	"errors"
	"testing"

	"github.com/windshare/windshare/core/pairing/internal/spake2"
)

func TestPairingCredentials(t *testing.T) {
	const service = "https://example.org/team/pair"
	const digits = "042193605"
	sender := testSender(t, service, digits)
	for _, tc := range []struct {
		name, service, digits string
	}{
		{"wrong secret", service, "042193606"},
		{"wrong slot", service, "043193605"},
		{"wrong service", "https://example.org/pair", digits},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkPairing(t, testSender(t, tc.service, tc.digits).password, sender, false)
		})
	}

	// Failed attempts cannot consume or corrupt the sender's derivation.
	receiver := testSender(t, "wss://EXAMPLE.org:443/team/pair/", digits).password
	for range 2 {
		checkPairing(t, receiver, sender, true)
	}
}

func testSender(t *testing.T, service, digits string) Sender {
	t.Helper()
	code, err := ParseCode(digits)
	if err != nil {
		t.Fatal(err)
	}
	sender, err := NewSender(contextForCode(t, service, digits), code)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sender.Destroy)
	return sender
}

func startPairing(t *testing.T, a spake2.Password, b Sender) ([]byte, *spake2.Pending, SenderAttempt) {
	t.Helper()
	pA, receiver, err := a.Start()
	if err != nil {
		t.Fatal(err)
	}
	defer receiver.Destroy()
	pB, attempt, err := b.Answer(pA)
	clear(pA)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(attempt.Destroy)
	cA, pending, err := receiver.Initiate(pB)
	clear(pB)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pending.Destroy)
	return cA, pending, attempt
}

func checkPairing(t *testing.T, a spake2.Password, b Sender, match bool) {
	t.Helper()
	cA, pending, attempt := startPairing(t, a, b)
	auth, err := attempt.Authenticate(cA)
	clear(cA)
	if !match {
		if !errors.Is(err, ErrAuthentication) || auth != (AuthenticatedAttempt{}) {
			t.Fatal("mismatched credentials released a proof or key")
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	cB, right := auth.take()
	defer clear(cB)
	defer clear(right)
	keyA, err := pending.Confirm(cB)
	if err != nil {
		t.Fatal(err)
	}
	left := keyA.TakeBytes()
	defer clear(left)
	if len(left) == 0 || !bytes.Equal(left, right) {
		t.Fatal("confirmed keys differ")
	}
}
