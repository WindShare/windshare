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
	sender := testPassword(t, service, digits)
	for _, tc := range []struct {
		name, service, digits string
	}{
		{"wrong secret", service, "042193606"},
		{"wrong slot", service, "043193605"},
		{"wrong service", "https://example.org/pair", digits},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkPairing(t, testPassword(t, tc.service, tc.digits), sender, false)
		})
	}

	// Failed attempts cannot consume or corrupt the sender's derivation.
	receiver := testPassword(t, "wss://EXAMPLE.org:443/team/pair/", digits)
	for range 2 {
		checkPairing(t, receiver, sender, true)
	}
}

func testPassword(t *testing.T, service, digits string) spake2.Password {
	t.Helper()
	code, err := ParseCode(digits)
	if err != nil {
		t.Fatal(err)
	}
	password, err := derivePassword(contextForCode(t, service, digits), code)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(password.Destroy)
	return password
}

func startPairing(t *testing.T, a, b spake2.Password) ([]byte, *spake2.Pending, *spake2.Response) {
	t.Helper()
	pA, receiver, err := a.Start()
	if err != nil {
		t.Fatal(err)
	}
	defer receiver.Destroy()
	pB, response, err := b.Answer(pA)
	clear(pA)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(response.Destroy)
	cA, pending, err := receiver.Initiate(pB)
	clear(pB)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pending.Destroy)
	return cA, pending, response
}

func checkPairing(t *testing.T, a, b spake2.Password, match bool) {
	t.Helper()
	cA, pending, response := startPairing(t, a, b)
	cB, keyB, err := response.Confirm(cA)
	clear(cA)
	if !match {
		if !errors.Is(err, spake2.ErrConfirmation) || cB != nil || keyB != nil {
			t.Fatal("mismatched credentials released a proof or key")
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	defer keyB.Destroy()
	keyA, err := pending.Confirm(cB)
	if err != nil {
		t.Fatal(err)
	}
	left, right := keyA.TakeBytes(), keyB.TakeBytes()
	defer clear(left)
	defer clear(right)
	if len(left) == 0 || !bytes.Equal(left, right) {
		t.Fatal("confirmed keys differ")
	}
}
