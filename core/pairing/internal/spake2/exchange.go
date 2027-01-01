package spake2

import (
	"crypto/rand"
	"errors"
	"io"
	"slices"

	"filippo.io/edwards25519"
)

var ErrExchange = errors.New("spake2: exchange already consumed")

// Receiver owns A's ephemeral secrets only until pB arrives. Even a bad
// response consumes them. B already has pA and can discard its scalars
// before returning pB.
type Receiver struct{ singleUse[*exchange] }

type exchange struct {
	binding    Binding
	w, private edwards25519.Scalar
	public     []byte
}

func (p Password) Start() (pA []byte, receiver *Receiver, err error) {
	return p.start(rand.Reader)
}

func (p Password) start(random io.Reader) ([]byte, *Receiver, error) {
	a, err := p.generate(random, pointM())
	if err != nil {
		return nil, nil, err
	}
	return slices.Clone(a.public), &Receiver{protect(a)}, nil
}

func (p Password) Answer(pA []byte) (pB []byte, response *Response, err error) {
	return p.answer(pA, rand.Reader)
}

func (p Password) answer(pA []byte, random io.Reader) ([]byte, *Response, error) {
	peer, err := decodePeerPoint(pA)
	if err != nil {
		return nil, nil, err
	}
	b, err := p.generate(random, pointN())
	if err != nil {
		return nil, nil, err
	}
	defer b.destroy()
	tt, err := b.transcript(peer, pointM(), peer.Bytes(), b.public)
	if err != nil {
		return nil, nil, err
	}
	response, err := tt.prepareResponse(b.binding.AAD[:])
	if err != nil {
		return nil, nil, err
	}
	return b.public, response, nil
}

func (r *Receiver) Initiate(pB []byte) (cA []byte, pending *Pending, err error) {
	a := r.take()
	if a == nil {
		return nil, nil, ErrExchange
	}
	defer a.destroy()
	peer, err := decodePeerPoint(pB)
	if err != nil {
		return nil, nil, err
	}
	tt, err := a.transcript(peer, pointN(), a.public, peer.Bytes())
	if err != nil {
		return nil, nil, err
	}
	return tt.initiate(a.binding.AAD[:])
}

func (r *Receiver) Destroy() {
	if a := r.take(); a != nil {
		a.destroy()
	}
}

func (e *exchange) destroy() { *e = exchange{} }

func (p Password) generate(random io.Reader, mask *edwards25519.Point) (*exchange, error) {
	e, err := p.snapshot()
	if err != nil {
		return nil, err
	}
	var masked, public edwards25519.Point
	defer func() { masked, public = edwards25519.Point{}, edwards25519.Point{} }()
	masked.ScalarMult(&e.w, mask)
	for {
		if err := sampleScalar(random, &e.private); err != nil {
			e.destroy()
			return nil, err
		}
		public.ScalarBaseMult(&e.private)
		public.Add(&public, &masked)
		// The wire profile excludes the identity even for a local point.
		if public.Equal(edwards25519.NewIdentityPoint()) == 0 {
			e.public = public.Bytes()
			return e, nil
		}
	}
}

func (e *exchange) transcript(peer, mask *edwards25519.Point, pA, pB []byte) (*transcript, error) {
	// RFC 9382 §3.3 includes the cofactor even for prime-order peers.
	// Keep K internal and encode w at fixed width only at this boundary.
	var k edwards25519.Point
	defer func() { k = edwards25519.Point{} }()
	k.ScalarMult(&e.w, mask)
	k.Subtract(peer, &k)
	k.ScalarMult(&e.private, &k)
	k.MultByCofactor(&k)
	shared := k.Bytes()
	defer clear(shared)
	w := e.w.Bytes()
	defer clear(w)
	slices.Reverse(w)
	tt, err := newTranscript(
		party{[]byte(e.binding.IdentityA), pA},
		party{[]byte(e.binding.IdentityB), pB}, shared, w,
	)
	if err != nil {
		return nil, err
	}
	// Whether unmasking gave the identity depends on w. Never signal that
	// through an early exit before the peer's confirmation is checked.
	tt.sharedIsIdentity = k.Equal(edwards25519.NewIdentityPoint())
	return tt, nil
}
