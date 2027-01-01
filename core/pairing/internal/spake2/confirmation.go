package spake2

import (
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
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
	expected         []byte
	ke               []byte
	sharedIsIdentity int
}

// Response holds only the proofs and tentative key while B waits for cA.
// Keeping the transcript instead would retain w for the network round trip.
type Response struct{ singleUse[response] }

type response struct {
	unconfirmed
	cB []byte
}

// initiate consumes A's transcript. Only the outbound proof can be sent
// before B authenticates the same transcript and associated data.
func (t *transcript) initiate(aad []byte) (cA []byte, pending *Pending, err error) {
	cA, cB, ke, err := t.confirmations(aad)
	if err != nil {
		return nil, nil, err
	}
	state := unconfirmed{expected: cB, ke: ke, sharedIsIdentity: t.sharedIsIdentity}
	return cA, &Pending{protect(state)}, nil
}

// Confirm consumes the attempt even on failure. A new attempt needs fresh
// group elements, never another guess against this transcript.
func (p *Pending) Confirm(cB []byte) (*SharedKey, error) {
	state := p.take()
	if state.expected == nil {
		return nil, ErrExchange
	}
	return state.verify(cB)
}

func (state unconfirmed) verify(incoming []byte) (*SharedKey, error) {
	defer clear(state.expected)
	matches := subtle.ConstantTimeCompare(state.expected, incoming)
	if len(incoming) != sha256.Size || matches&^state.sharedIsIdentity != 1 {
		clear(state.ke)
		return nil, ErrConfirmation
	}
	return &SharedKey{protect(state.ke)}, nil
}

// Destroy reports whether this call consumed the exchange. Even a malformed
// delivery must compete with confirmation before reporting a peer error.
func (p *Pending) Destroy() bool {
	state := p.take()
	if state.expected == nil {
		return false
	}
	state.destroy()
	return true
}

func (state unconfirmed) destroy() {
	clear(state.ke)
	clear(state.expected)
}

func (t *transcript) prepareResponse(aad []byte) (*Response, error) {
	cA, cB, ke, err := t.confirmations(aad)
	if err != nil {
		return nil, err
	}
	state := unconfirmed{expected: cA, ke: ke, sharedIsIdentity: t.sharedIsIdentity}
	return &Response{protect(response{unconfirmed: state, cB: cB})}, nil
}

// Only successful verification releases either cB or Ke to the sender.
func (r *Response) Confirm(cA []byte) (cB []byte, key *SharedKey, err error) {
	state := r.take()
	// A late callback has no proof left to verify. Reporting a mismatch
	// here would charge the sender's failure budget a second time.
	if state.cB == nil {
		return nil, nil, ErrExchange
	}
	key, err = state.verify(cA)
	if err != nil {
		clear(state.cB)
		return nil, nil, err
	}
	return state.cB, key, nil
}

func (r *Response) Destroy() {
	state := r.take()
	state.destroy()
	clear(state.cB)
}

func (t *transcript) confirmations(aad []byte) (cA, cB, ke []byte, err error) {
	tt := t.take()
	defer clear(tt)
	if len(tt) == 0 || len(aad) > maxAADBytes {
		return nil, nil, nil, ErrTranscript
	}
	digest := sha256.Sum256(tt)
	defer clear(digest[:])
	kc, err := confirmationKeys(digest[keyBytes:], aad)
	if err != nil {
		return nil, nil, nil, err
	}
	defer clear(kc)
	return proof(kc[:keyBytes], tt), proof(kc[keyBytes:], tt), append([]byte(nil), digest[:keyBytes]...), nil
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
