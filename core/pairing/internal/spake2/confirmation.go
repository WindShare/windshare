package spake2

import (
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
)

const (
	keyBytes          = sha256.Size / 2
	confirmationLabel = "ConfirmationKeys"
	// RFC 9382 §3.2 expresses the bound in bits.
	maxAADBytes = ((1 << 16) - 128) / 8
)

var ErrConfirmation = errors.New("spake2: key confirmation failed")

// SharedKey holds only Ke. Explicitly transferring ownership lets the next
// key schedule erase it without retaining another copy in the handshake.
type SharedKey struct{ singleUse[[]byte] }

func (k *SharedKey) TakeBytes() []byte { return k.take() }
func (k *SharedKey) Destroy()          { clear(k.take()) }

type Pending struct{ singleUse[unconfirmed] }

type unconfirmed struct {
	expectedB []byte
	ke        []byte
}

// Initiate consumes A's transcript. Only the outbound proof can be sent
// before B authenticates the same transcript and associated data.
func (t *Transcript) Initiate(aad []byte) (cA []byte, pending *Pending, err error) {
	tt := t.take()
	defer clear(tt)
	ke, kc, err := derive(tt, aad)
	if err != nil {
		return nil, nil, err
	}
	defer clear(kc)
	state := unconfirmed{
		expectedB: proof(kc[keyBytes:], tt),
		ke:        ke,
	}
	return proof(kc[:keyBytes], tt), &Pending{protect(state)}, nil
}

// Confirm consumes the attempt even on failure. A new attempt needs fresh
// group elements, never another guess against this transcript.
func (p *Pending) Confirm(cB []byte) (*SharedKey, error) {
	state := p.take()
	defer clear(state.expectedB)
	if len(cB) != sha256.Size || !hmac.Equal(state.expectedB, cB) {
		clear(state.ke)
		return nil, ErrConfirmation
	}
	return &SharedKey{protect(state.ke)}, nil
}

func (p *Pending) Destroy() {
	state := p.take()
	clear(state.ke)
	clear(state.expectedB)
}

// Respond consumes B's transcript. Withhold both cB and Ke until cA
// verifies, so the sender cannot accidentally authorize an unverified peer.
func (t *Transcript) Respond(aad, cA []byte) (cB []byte, key *SharedKey, err error) {
	tt := t.take()
	defer clear(tt)
	ke, kc, err := derive(tt, aad)
	if err != nil {
		return nil, nil, err
	}
	defer clear(kc)
	expected := proof(kc[:keyBytes], tt)
	defer clear(expected)
	if !hmac.Equal(expected, cA) {
		clear(ke)
		return nil, nil, ErrConfirmation
	}
	return proof(kc[keyBytes:], tt), &SharedKey{protect(ke)}, nil
}

func derive(tt, aad []byte) (ke, kc []byte, err error) {
	if len(tt) == 0 || len(aad) > maxAADBytes {
		return nil, nil, ErrTranscript
	}
	digest := sha256.Sum256(tt)
	defer clear(digest[:])
	kc, err = confirmationKeys(digest[keyBytes:], aad)
	if err != nil {
		return nil, nil, err
	}
	return append([]byte(nil), digest[:keyBytes]...), kc, nil
}

func confirmationKeys(ka, aad []byte) ([]byte, error) {
	// The RFC includes AAD only in HKDF info, with no separator or length.
	return hkdf.Key(sha256.New, ka, nil, confirmationLabel+string(aad), 2*keyBytes)
}

func proof(key, tt []byte) []byte {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write(tt)
	return mac.Sum(nil)
}
