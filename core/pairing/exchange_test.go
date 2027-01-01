package pairing

import (
	"testing"

	"github.com/windshare/windshare/core/pairing/internal/spake2"
)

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

func startPairing(t *testing.T, a spake2.Password, b Sender) ([]byte, DeliveryReceiver, SenderAttempt) {
	t.Helper()
	// Share the expensive derivation across fault cases, but never the attempt.
	pA, receiver, err := startReceiver(a)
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
