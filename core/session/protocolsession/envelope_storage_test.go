package protocolsession

import (
	"bytes"
	"crypto/cipher"
	"errors"
	"testing"
)

type detachedSealOutput struct {
	cipher.AEAD
	truncate bool
}

func (a detachedSealOutput) Seal(_ []byte, nonce, plaintext, aad []byte) []byte {
	result := a.AEAD.Seal(nil, nonce, plaintext, aad)
	if a.truncate {
		return result[:len(result)-1]
	}
	return result
}

func TestSealerUsesReturnedCiphertext(t *testing.T) {
	_, key, binding := loadEnvelopeVector(t, "sender-signed-operation-error")
	sealer, err := NewEnvelopeSealer(key, binding, repeatingNonceReader{})
	if err != nil {
		t.Fatal(err)
	}
	opener := mustOpener(t, key, binding)
	sealer.aead = detachedSealOutput{AEAD: sealer.aead}
	header := []byte{FragmentCodecVersion, byte(MessageBlockFragment), 1, 0}
	header = OperationID(1).AppendBigEndian(header)
	source := BorrowFragmentSource([]byte("shared payload"))
	msg, err := source.BorrowedMessage(header, 0, source.Len())
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := sealer.SealMessage(msg)
	if err != nil {
		t.Fatal(err)
	}
	opened, err := opener.OpenMessageOwned(sealed.Frame)
	if err != nil || !bytes.Equal(opened.Message.Body(), msg.Body()) {
		t.Fatalf("detached ciphertext did not round-trip: %v", err)
	}
}

func TestSealerRetiresLaneOnWrongCiphertextSize(t *testing.T) {
	_, key, binding := loadEnvelopeVector(t, "sender-signed-operation-error")
	sealer, err := NewEnvelopeSealer(key, binding, repeatingNonceReader{})
	if err != nil {
		t.Fatal(err)
	}
	sealer.aead = detachedSealOutput{AEAD: sealer.aead, truncate: true}
	sealed, err := sealer.Seal(nil)
	if !errors.Is(err, ErrEnvelopeMalformed) || sealed.Frame != nil {
		t.Fatalf("unexpected seal result: frame length %d, err %v", len(sealed.Frame), err)
	}
	if _, err := sealer.NextSequence(); !errors.Is(err, ErrEnvelopeClosed) {
		t.Fatalf("next sequence after malformed output: %v", err)
	}
}
