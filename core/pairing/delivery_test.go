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
	if _, err := decryptCapability(aead, cB, sealed); !errors.Is(err, errDelivery) {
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
	sender := testPassword(t, "https://example.org/team/pair", digits)
	receiver := testPassword(t, "wss://EXAMPLE.org:443/team/pair/", digits)
	want := deliveryLink(t)
	want.Relays = append(want.Relays, "wss://relay.example/a%2Fb?token=abc")
	want.NodeAliases = []string{"jp1", "sg1"}

	t.Run("retained authority", func(t *testing.T) {
		cA, pending, response := startPairing(t, receiver, sender)
		source := want.Clone()
		delivery, err := prepareDelivery(response, cA, source)
		if err != nil {
			t.Fatal(err)
		}
		defer delivery.destroy()
		assertDeliveryPrivate(t, delivery)
		if duplicate, err := prepareDelivery(response, cA, source); !errors.Is(err, spake2.ErrConfirmation) || duplicate.releaseInitial() != nil {
			t.Fatal("sender sealed a second delivery")
		}
		clear(source.ReadSecret)
		clear(source.PKHash)
		clear(source.Relays)
		clear(source.NodeAliases)
		wire := delivery.releaseInitial()
		if bytes.Contains(wire, want.ReadSecret) || bytes.Contains(wire, []byte(want.Relays[1])) {
			t.Fatal("plaintext authority on the wire")
		}
		opened, err := openDelivery(pending, wire)
		if err != nil {
			t.Fatal(err)
		}
		assertDeliveryPrivate(t, opened)
		key := opened.state.receiptKey
		if !bytes.Equal(key, delivery.state.keys.receipt) {
			t.Fatal("receipt keys differ")
		}
		rejectDelivery(t, pending, wire, spake2.ErrConfirmation)
		clear(wire)
		got := acceptDelivery(t, opened)
		assertCleared(t, key)
		delivery.destroy()
		opened.destroy()
		join := got.Clone()
		clear(join.ReadSecret)
		clear(join.PKHash)
		if !reflect.DeepEqual(got, want) {
			t.Fatal("disposing the delivery or a failed JOIN corrupted a retry")
		}
	})

	t.Run("authenticated malformed capability", func(t *testing.T) {
		cA, pending, response := startPairing(t, receiver, sender)
		cB, key, err := response.Confirm(cA)
		if err != nil {
			t.Fatal(err)
		}
		keys, err := deriveDeliveryKeys(key.TakeBytes(), cB)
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
		rejectDelivery(t, pending, payload, errDelivery)
	})

	t.Run("disposal", func(t *testing.T) {
		_, delivery := deliver(t, receiver, sender, want)
		checkDeliveryDisposal(t, delivery)
	})

	t.Run("rejected input", func(t *testing.T) {
		cA, _, response := startPairing(t, receiver, sender)
		wrong := bytes.Clone(cA)
		wrong[0] ^= 1
		for _, proof := range [][]byte{wrong, cA} {
			delivery, err := prepareDelivery(response, proof, want)
			if !errors.Is(err, spake2.ErrConfirmation) || delivery.releaseInitial() != nil {
				t.Fatal("released a delivery after failed authentication")
			}
		}
		cA, _, response = startPairing(t, receiver, sender)
		delivery, err := prepareDelivery(response, cA, link.Link{})
		if err == nil || delivery.releaseInitial() != nil {
			t.Fatal("released a malformed capability")
		}
		if _, err := prepareDelivery(response, cA, want); !errors.Is(err, spake2.ErrConfirmation) {
			t.Fatal("failed encoding left a reusable attempt")
		}
	})

	t.Run("maximum payload", func(t *testing.T) {
		capability := want.Clone()
		plain, err := capability.EncodePortable()
		if err != nil {
			t.Fatal(err)
		}
		capability.Relays[1] += strings.Repeat("a", link.MaximumPortableBytes-len(plain))
		clear(plain)
		pending, delivery := deliver(t, receiver, sender, capability)
		wire := delivery.releaseInitial()
		if len(wire) != maxDeliveryBytes {
			t.Fatal("incorrect maximum frame budget")
		}
		opened, err := openDelivery(pending, wire)
		defer opened.destroy()
		if err != nil || !reflect.DeepEqual(acceptDelivery(t, opened), capability) {
			t.Fatal("maximum capability did not survive delivery")
		}
	})

	t.Run("cross session", func(t *testing.T) {
		_, first := deliver(t, receiver, sender, want)
		original := first.releaseInitial()
		for _, whole := range []bool{true, false} {
			pending, second := deliver(t, receiver, sender, want)
			wire := second.releaseInitial()
			mixed := bytes.Clone(original)
			wantErr := spake2.ErrConfirmation
			if !whole {
				copy(mixed, wire[:senderProofBytes])
				wantErr = errDelivery
			}
			rejectDelivery(t, pending, mixed, wantErr)
			rejectDelivery(t, pending, wire, spake2.ErrConfirmation)
		}
	})

	for _, tc := range []struct {
		name    string
		change  func([]byte) []byte
		wantErr error
	}{
		{"missing", func([]byte) []byte { return nil }, errDelivery},
		{"proof only", func(b []byte) []byte { return b[:senderProofBytes] }, errDelivery},
		{"oversize", func([]byte) []byte { return make([]byte, maxDeliveryBytes+1) }, errDelivery},
		{"truncated", func(b []byte) []byte { return b[:len(b)-1] }, errDelivery},
		{"trailing", func(b []byte) []byte { return append(b, 0) }, errDelivery},
		{"proof", func(b []byte) []byte { b[0] ^= 1; return b }, spake2.ErrConfirmation},
		{"nonce", func(b []byte) []byte { b[senderProofBytes] ^= 1; return b }, errDelivery},
		{"ciphertext", func(b []byte) []byte { b[senderProofBytes+gcmNonceBytes] ^= 1; return b }, errDelivery},
		{"tag", func(b []byte) []byte { b[len(b)-1] ^= 1; return b }, errDelivery},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pending, delivery := deliver(t, receiver, sender, want)
			wire := delivery.releaseInitial()
			rejectDelivery(t, pending, tc.change(bytes.Clone(wire)), tc.wantErr)
			rejectDelivery(t, pending, wire, spake2.ErrConfirmation)
		})
	}
}

func deliver(t *testing.T, a, b spake2.Password, capability link.Link) (*spake2.Pending, sealedDelivery) {
	t.Helper()
	cA, pending, response := startPairing(t, a, b)
	delivery, err := prepareDelivery(response, cA, capability)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(delivery.destroy)
	return pending, delivery
}

func rejectDelivery(t *testing.T, pending *spake2.Pending, wire []byte, want error) {
	t.Helper()
	got, err := openDelivery(pending, wire)
	if !errors.Is(err, want) || got != (openedDelivery{}) {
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

func checkDeliveryDisposal(t *testing.T, delivery sealedDelivery) {
	t.Helper()
	cached := delivery.state.payload
	original := bytes.Clone(cached)
	keys := delivery.state.keys
	receipt, recovery := keys.receipt, keys.recovery
	alias := delivery
	var wg sync.WaitGroup
	wg.Go(alias.destroy)
	inFlight := delivery.releaseInitial()
	wg.Wait()
	if inFlight != nil && !bytes.Equal(inFlight, original) {
		t.Fatal("partially erased delivery released")
	}
	assertCleared(t, cached, receipt, recovery)
	for _, closed := range []sealedDelivery{delivery, alias, {}} {
		closed.destroy()
		if closed.releaseInitial() != nil || closed.recoveryProof() != nil {
			t.Fatal("closed cache released a delivery")
		}
	}
}
