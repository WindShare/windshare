package spake2

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"io"
	"slices"
	"testing"

	"filippo.io/edwards25519"
)

func fixturePassword(t *testing.T) Password {
	t.Helper()
	// The leading-zero scalar from pairing-derive.json checks fixed-width w.
	encoded := decode(t, "00b1e2f7331a75b25f4a5045a29147adfd125a39ae6165f06b84d2efd46b0c4c")
	slices.Reverse(encoded)
	w, err := edwards25519.NewScalar().SetCanonicalBytes(encoded)
	if err != nil {
		t.Fatal(err)
	}
	const domain = "windshare/pairing/v1"
	password := NewPassword(w, Binding{
		IdentityA: domain + "/receiver", IdentityB: domain + "/sender",
		AAD: sha256.Sum256([]byte(domain + "/confirmation\x00" + "000" + "https://example.org/Team/v2/pairing")),
	})
	w.Set(edwards25519.NewScalar())
	t.Cleanup(password.Destroy)
	return password
}

func TestExchangeKnownAnswer(t *testing.T) {
	// Independently computed with @noble/curves and node:crypto. Checked
	// both public points and K = [8xy]P against libsodium (no clamping).
	password := fixturePassword(t)
	x, y := [scalarBytes]byte{2, 1}, [scalarBytes]byte{4, 3}
	pA, a, err := password.start(bytes.NewReader(x[:]))
	if err != nil || !bytes.Equal(pA, decode(t, "ab8d558326303f006bcc52097d2e50e54c8b927ef4a72667e09338790bd1229d")) {
		t.Fatal("unexpected receiver point")
	}
	pB, b, err := password.answer(pA, bytes.NewReader(y[:]))
	if err != nil || !bytes.Equal(pB, decode(t, "f01b1920c65b001224457a110bf598fd24a9cfc9013afacbcb751605bb873e72")) {
		t.Fatal("unexpected sender point")
	}
	clear(pA)
	cA, pending, err := a.Initiate(pB)
	if err != nil || !bytes.Equal(cA, decode(t, "626b4a122e6c23aaceb9eeec1964cf4846503eaa66b1a284a79f994c6af35476")) {
		t.Fatal("unexpected receiver confirmation")
	}
	cB, keyB, err := b.Confirm(cA)
	if err != nil || !bytes.Equal(cB, decode(t, "098f2c0d723eb01473acbffd7c85212565245caceed8b6a7c16e51ad9cdf81bd")) {
		t.Fatal("unexpected sender confirmation")
	}
	keyA, err := pending.Confirm(cB)
	if err != nil {
		t.Fatal(err)
	}
	expected := decode(t, "13a5f12891deb61ed77780fd12bbce59")
	if !bytes.Equal(keyA.TakeBytes(), expected) || !bytes.Equal(keyB.TakeBytes(), expected) {
		t.Fatal("unexpected confirmed key")
	}
}

func TestExchangeRejectsInvalidPoints(t *testing.T) {
	p := fixturePassword(t)
	// B must validate before requesting randomness or touching the password.
	invalid := edwards25519.NewIdentityPoint().Bytes()
	if out, state, err := (Password{}).answer(invalid, bytes.NewReader(nil)); !errors.Is(err, ErrPeerPoint) || out != nil || state != nil {
		t.Fatal("invalid pA was not rejected first")
	}
	_, a, err := p.Start()
	if err != nil {
		t.Fatal(err)
	}
	alias := *a
	secrets := *a.slot.Load()
	if proof, next, err := a.Initiate(invalid); !errors.Is(err, ErrPeerPoint) || proof != nil || next != nil {
		t.Fatal("invalid pB produced confirmation material")
	}
	checkErased(t, secrets)
	if _, _, err := alias.Initiate(pointN().Bytes()); !errors.Is(err, ErrExchange) {
		t.Fatal("invalid input left a reusable receiver")
	}
}

func TestExchangeRejectsIdentityAtConfirmation(t *testing.T) {
	p := fixturePassword(t)
	masked := func(mask *edwards25519.Point) []byte {
		return new(edwards25519.Point).ScalarMult(&p.state.w, mask).Bytes()
	}
	// Both wire points pass public validation. Neither side may reveal a
	// special failure before confirmation or accept even a matching MAC.
	pB, b, err := p.Answer(masked(pointM()))
	if err != nil || len(pB) == 0 {
		t.Fatal("sender rejected before confirmation")
	}
	cA := slices.Clone(b.slot.Load().expected)
	if proof, key, err := b.Confirm(cA); !errors.Is(err, ErrConfirmation) || proof != nil || key != nil {
		t.Fatal("sender accepted an identity shared point")
	}
	_, a, err := p.Start()
	if err != nil {
		t.Fatal(err)
	}
	proof, pending, err := a.Initiate(masked(pointN()))
	if err != nil || len(proof) == 0 {
		t.Fatal("receiver rejected before confirmation")
	}
	cB := slices.Clone(pending.slot.Load().expected)
	if key, err := pending.Confirm(cB); !errors.Is(err, ErrConfirmation) || key != nil {
		t.Fatal("receiver accepted an identity shared point")
	}
}

func TestEphemeralRandomness(t *testing.T) {
	p := fixturePassword(t)
	// Zero and non-canonical samples must be retried, never reduced.
	zero, high := make([]byte, scalarBytes), bytes.Repeat([]byte{0xff}, scalarBytes)
	valid := [scalarBytes]byte{1}
	valid[scalarBytes-1] = 0xf0 // 2^252 + 1 after masking, still canonical.
	stream := bytes.NewReader(slices.Concat(zero, high, valid[:]))
	_, a, err := p.start(stream)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Destroy()
	valid[scalarBytes-1] = 0x10
	if stream.Len() != 0 || !bytes.Equal((*a.slot.Load()).private.Bytes(), valid[:]) {
		t.Fatal("incorrect rejection sampling or high-bit mask")
	}
	truncated := func() io.Reader { return bytes.NewReader(valid[1:]) }
	if point, next, err := p.start(truncated()); !errors.Is(err, io.ErrUnexpectedEOF) || point != nil || next != nil {
		t.Fatal("receiver accepted partial randomness")
	}
	if point, next, err := p.answer(pointM().Bytes(), truncated()); !errors.Is(err, io.ErrUnexpectedEOF) || point != nil || next != nil {
		t.Fatal("sender accepted partial randomness")
	}
}
