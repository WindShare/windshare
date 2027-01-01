package pairing

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/windshare/windshare/core/link"
	"github.com/windshare/windshare/core/pairing/internal/spake2"
)

func deliveryLink(t *testing.T) link.Link {
	t.Helper()
	capability, err := link.Parse("https://share.example/app/tVW-68OSeLBZTpU-#AgABAgMEBQYHCAkKCwwNDg8kQqCgOKPbpFQm33t9wk_E")
	if err != nil {
		t.Fatal(err)
	}
	return capability
}

func TestDeliveryKnownAnswer(t *testing.T) {
	// Web Crypto HKDF + AES-GCM over v2-identity's implicit-origin capability,
	// using the confirmed outputs of spake2.TestExchangeKnownAnswer.
	decode := func(raw string) []byte {
		t.Helper()
		out, err := hex.DecodeString(raw)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	ke := decode("13a5f12891deb61ed77780fd12bbce59")
	cB := decode("098f2c0d723eb01473acbffd7c85212565245caceed8b6a7c16e51ad9cdf81bd")
	sealed := decode("000102030405060708090a0b6c3b6cdc868a0a3d65a1f40bcbe4484b8fbbbf31f9affdbe08c5a22b89cc9aff9c270def" +
		"05bf065fb7e42526e9023366d72dcb704e2b7e79275cf6c8de33ecbccc7e401c982680b87bc64643bbc3fbd6a1a1933dff7fd6")
	keys, err := deriveDeliveryKeys(ke, cB)
	if err != nil {
		t.Fatal(err)
	}
	defer keys.destroy()
	assertDeliveryPrivate(t, keys)
	encryption := keys.encryption
	aead, err := keys.takeCipher()
	if err != nil {
		t.Fatal(err)
	}
	assertCleared(t, ke, encryption)
	if !bytes.Equal(keys.receipt, decode("9390f073154b659eddbf6efee68e6dba9bdccbd1fde18edec282fecb670a1511")) ||
		!bytes.Equal(keys.recovery, decode("8706d7819733136ee98ac017f9a15fcc5e52dbe678258bd8acb4fdd7a1286959")) {
		t.Fatal("unexpected continuation keys")
	}
	// Independently calculated with Node's crypto.createHmac over the same WSP4.
	tag := receiptMAC(keys.receipt, bytes.Join([][]byte{cB, sealed}, nil))
	if !bytes.Equal(tag, decode("fb1ab8994b5471d76e58494a6e4d64d1038206e58c692cb73fd896b75f2b3ed3")) {
		t.Fatal("unexpected WSP5 receipt")
	}
	// Web Crypto HMAC over the recovery domain, cB and the first big-endian counter.
	request := recoveryRequest(keys.recovery, cB, 1)
	if !bytes.Equal(request, decode("000000014fd9ec1c1a0812899fddeb38152926c6d876f1154522e48ff4be83fdbf3a5ae0")) {
		t.Fatal("unexpected recovery request")
	}
	got, err := decryptCapability(aead, cB, sealed)
	if err != nil {
		t.Fatal(err)
	}
	assertSameCapability(t, deliveryLink(t), got)
	cB[0] ^= 1
	if _, err := decryptCapability(aead, cB, sealed); !errors.Is(err, ErrInvalidDelivery) {
		t.Fatal("wrong associated data accepted")
	}
}

func assertSameCapability(t *testing.T, want, got link.Link) {
	t.Helper()
	expected, err := want.EncodePortable()
	if err != nil {
		t.Fatal(err)
	}
	defer clear(expected)
	actual, err := got.EncodePortable()
	defer clear(actual)
	if err != nil || !bytes.Equal(actual, expected) {
		t.Fatal("delivery changed the portable capability")
	}
}

func TestCapabilityDelivery(t *testing.T) {
	const digits = "042193605"
	sender := testSender(t, "https://example.org/team/pair", digits)
	receiver := testSender(t, "wss://EXAMPLE.org:443/team/pair/", digits).password
	want := deliveryLink(t)
	want.Relays = append(want.Relays, "wss://relay.example/a%2Fb?token=abc")
	want.NodeAliases = []string{"jp1", "sg1"}

	t.Run("retained authority", func(t *testing.T) {
		source := want.Clone()
		pending, prepared := prepare(t, receiver, sender, source)
		discardCapability(source)
		wire, delivery, err := prepared.Commit()
		if err != nil {
			t.Fatal(err)
		}
		defer delivery.Destroy()
		assertDeliveryPrivate(t, delivery)
		if bytes.Contains(wire, want.ReadSecret) || bytes.Contains(wire, []byte(want.Relays[1])) {
			t.Fatal("plaintext authority on the wire")
		}
		opened, err := pending.Open(wire)
		if err != nil {
			t.Fatal(err)
		}
		assertDeliveryPrivate(t, opened)
		key := opened.state.receiptKey
		if !bytes.Equal(key, delivery.state.keys.receipt) {
			t.Fatal("receipt keys differ")
		}
		rejectDelivery(t, pending, wire, ErrInactive)
		clear(wire)
		got := acceptDelivery(t, opened)
		assertCleared(t, key)
		delivery.Destroy()
		opened.Destroy()
		join := got.Clone()
		clear(join.ReadSecret)
		clear(join.PKHash)
		if !reflect.DeepEqual(got, want) {
			t.Fatal("disposing the delivery or a failed JOIN corrupted a retry")
		}
	})

	t.Run("authenticated malformed capability", func(t *testing.T) {
		cA, pending, attempt := startPairing(t, receiver, sender)
		auth, err := attempt.Authenticate(cA)
		if err != nil {
			t.Fatal(err)
		}
		cB, ke := auth.take()
		defer clear(cB)
		keys, err := deriveDeliveryKeys(ke, cB)
		if err != nil {
			t.Fatal(err)
		}
		defer keys.destroy()
		aead, err := keys.takeCipher()
		if err != nil {
			t.Fatal(err)
		}
		plain, err := want.EncodePortable()
		if err != nil {
			t.Fatal(err)
		}
		defer clear(plain)
		plain[1] ^= 1 // Unknown suite, sealed by the correct peer.
		payload := aead.Seal(bytes.Clone(cB), nil, plain, cB)
		rejectDelivery(t, pending, payload, ErrInvalidDelivery)
	})

	t.Run("disposal", func(t *testing.T) {
		_, delivery := prepare(t, receiver, sender, want)
		checkDeliveryDisposal(t, delivery)
	})

	t.Run("maximum payload", func(t *testing.T) {
		capability := want.Clone()
		plain, err := capability.EncodePortable()
		if err != nil {
			t.Fatal(err)
		}
		capability.Relays[1] += strings.Repeat("a", link.MaximumPortableBytes-len(plain))
		clear(plain)
		pending, _, wire := deliver(t, receiver, sender, capability)
		if len(wire) != maxDeliveryBytes {
			t.Fatal("incorrect maximum frame budget")
		}
		opened, err := pending.Open(wire)
		defer opened.Destroy()
		if err != nil || !reflect.DeepEqual(acceptDelivery(t, opened), capability) {
			t.Fatal("maximum capability did not survive delivery")
		}
	})

	t.Run("cross session", func(t *testing.T) {
		_, _, original := deliver(t, receiver, sender, want)
		for _, whole := range []bool{true, false} {
			pending, _, wire := deliver(t, receiver, sender, want)
			mixed := bytes.Clone(original)
			wantErr := ErrAuthentication
			if !whole {
				copy(mixed, wire[:senderProofBytes])
				wantErr = ErrInvalidDelivery
			}
			rejectDelivery(t, pending, mixed, wantErr)
			rejectDelivery(t, pending, wire, ErrInactive)
		}
	})

	for _, tc := range []struct {
		name    string
		change  func([]byte) []byte
		wantErr error
	}{
		{"missing", func([]byte) []byte { return nil }, ErrInvalidDelivery},
		{"proof only", func(b []byte) []byte { return b[:senderProofBytes] }, ErrInvalidDelivery},
		{"oversize", func([]byte) []byte { return make([]byte, maxDeliveryBytes+1) }, ErrInvalidDelivery},
		{"truncated", func(b []byte) []byte { return b[:len(b)-1] }, ErrInvalidDelivery},
		{"trailing", func(b []byte) []byte { return append(b, 0) }, ErrInvalidDelivery},
		{"proof", func(b []byte) []byte { b[0] ^= 1; return b }, ErrAuthentication},
		{"nonce", func(b []byte) []byte { b[senderProofBytes] ^= 1; return b }, ErrInvalidDelivery},
		{"ciphertext", func(b []byte) []byte { b[senderProofBytes+gcmNonceBytes] ^= 1; return b }, ErrInvalidDelivery},
		{"tag", func(b []byte) []byte { b[len(b)-1] ^= 1; return b }, ErrInvalidDelivery},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pending, _, wire := deliver(t, receiver, sender, want)
			rejectDelivery(t, pending, tc.change(bytes.Clone(wire)), tc.wantErr)
			rejectDelivery(t, pending, wire, ErrInactive)
		})
	}
}

func prepare(t *testing.T, a spake2.Password, b Sender, capability link.Link) (DeliveryReceiver, PreparedDelivery) {
	t.Helper()
	cA, pending, attempt := startPairing(t, a, b)
	auth, err := attempt.Authenticate(cA)
	clear(cA)
	if err != nil {
		t.Fatal(err)
	}
	defer auth.Destroy()
	delivery, err := auth.Prepare(capability)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(delivery.Destroy)
	return pending, delivery
}

func deliver(t *testing.T, a spake2.Password, b Sender, capability link.Link) (DeliveryReceiver, PendingReceipt, []byte) {
	t.Helper()
	pending, prepared := prepare(t, a, b, capability)
	wire, receipt, err := prepared.Commit()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(receipt.Destroy)
	return pending, receipt, wire
}

func rejectDelivery(t *testing.T, pending DeliveryReceiver, wire []byte, want error) {
	t.Helper()
	got, err := pending.Open(wire)
	if !errors.Is(err, want) || got != (OpenedDelivery{}) {
		t.Fatalf("expected %v without an opened delivery, got %v", want, err)
	}
}

func assertDeliveryPrivate(t *testing.T, value any) {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil || string(raw) != "{}" {
		t.Fatal("serialized delivery state")
	}
	for _, format := range []string{"%v", "%+v", "%#v", "%x", "%s"} {
		if !strings.HasPrefix(fmt.Sprintf(format, value), "[pairing ") {
			t.Fatal("formatted delivery state")
		}
	}
}

func assertCleared(t *testing.T, buffers ...[]byte) {
	t.Helper()
	for _, b := range buffers {
		if len(b) == 0 || !bytes.Equal(b, make([]byte, len(b))) {
			t.Fatal("retained delivery material")
		}
	}
}

func checkDeliveryDisposal(t *testing.T, delivery PreparedDelivery) {
	t.Helper()
	p := delivery.ready.Load()
	cached := p.cache.payload
	original := bytes.Clone(cached)
	keys := p.cache.keys
	alias := delivery
	var wg sync.WaitGroup
	wg.Go(alias.Destroy)
	wire, receipt, err := delivery.Commit()
	wg.Wait()
	if err == nil {
		if !bytes.Equal(wire, original) || !bytes.Equal(receipt.RecoveryProof(), original[:senderProofBytes]) {
			t.Fatal("late disposal corrupted a committed delivery")
		}
		receipt.Destroy()
		clear(wire)
	} else if !errors.Is(err, ErrInactive) || wire != nil || receipt != (PendingReceipt{}) {
		t.Fatal("cancelled delivery released state")
	}
	assertCleared(t, p.wire, cached, keys.receipt, keys.recovery)
	for _, closed := range []PreparedDelivery{delivery, alias, {}} {
		closed.Destroy()
		if wire, next, err := closed.Commit(); !errors.Is(err, ErrInactive) || wire != nil || next != (PendingReceipt{}) {
			t.Fatal("closed cache released a delivery")
		}
	}
}
