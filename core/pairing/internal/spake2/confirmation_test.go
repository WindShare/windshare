package spake2

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/windshare/windshare/core/internal/testvec"
)

type vector struct {
	IdentityA, IdentityB         string
	PA, PB, SharedPoint, W       string
	TT, Ke, Ka, KcA, KcB, CA, CB string
}

func vectors(t *testing.T) []testvec.Case {
	t.Helper()
	f, err := testvec.Load("../../../testvectors/spake2-rfc9382.json")
	if err != nil {
		t.Fatal(err)
	}
	if f.Kind != "spake2-rfc9382" || len(f.Cases) != 4 {
		t.Fatal("expected all four RFC 9382 Appendix B identity combinations")
	}
	return f.Cases
}

func decode(t *testing.T, raw string) []byte {
	t.Helper()
	b, err := hex.DecodeString(raw)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func (v vector) transcript(t *testing.T) *transcript {
	t.Helper()
	tt, err := newTranscript(
		party{[]byte(v.IdentityA), decode(t, v.PA)}, party{[]byte(v.IdentityB), decode(t, v.PB)},
		decode(t, v.SharedPoint), decode(t, v.W),
	)
	if err != nil {
		t.Fatal(err)
	}
	return tt
}

func (t *transcript) respond(aad, cA []byte) ([]byte, *SharedKey, error) {
	response, err := t.prepareResponse(aad)
	if err != nil {
		return nil, nil, err
	}
	return response.Confirm(cA)
}

func TestRFC9382(t *testing.T) {
	for _, tc := range vectors(t) {
		t.Run(tc.Name, func(t *testing.T) {
			var v vector
			if err := tc.Decode(&v); err != nil {
				t.Fatal(err)
			}
			a, b := v.transcript(t), v.transcript(t)
			raw := *a.slot.Load()
			if !bytes.Equal(raw, decode(t, v.TT)) {
				t.Fatal("transcript differs from RFC")
			}
			hash := sha256.Sum256(raw)
			if !bytes.Equal(hash[:], decode(t, v.Ke+v.Ka)) {
				t.Fatal("Ke || Ka differs from RFC")
			}
			kc, err := confirmationKeys(hash[keyBytes:], nil)
			if err != nil || !bytes.Equal(kc, decode(t, v.KcA+v.KcB)) {
				t.Fatal("KcA || KcB differs from RFC")
			}
			checkExchange(t, a, b, nil, v.CA, v.CB, v.Ke)
		})
	}
}

func checkExchange(t *testing.T, a, b *transcript, aad []byte, wantA, wantB, wantKey string) {
	t.Helper()
	cA, pending, err := a.initiate(aad)
	if err != nil || !bytes.Equal(cA, decode(t, wantA)) {
		t.Fatal("unexpected cA")
	}
	cB, keyB, err := b.respond(aad, cA)
	if err != nil || !bytes.Equal(cB, decode(t, wantB)) {
		t.Fatal("unexpected cB")
	}
	keyA, err := pending.Confirm(cB)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []*SharedKey{keyA, keyB} {
		if !bytes.Equal(key.TakeBytes(), decode(t, wantKey)) || key.TakeBytes() != nil {
			t.Fatal("expected exactly one transfer of Ke")
		}
	}
	if key, err := pending.Confirm(cB); !errors.Is(err, ErrExchange) || key != nil {
		t.Fatal("repeated confirmation released a key")
	}
	if _, _, err := b.respond(aad, cA); !errors.Is(err, ErrTranscript) {
		t.Fatal("reused B transcript")
	}
}

func firstVector(t *testing.T) vector {
	t.Helper()
	var v vector
	if err := vectors(t)[0].Decode(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestBinaryAAD(t *testing.T) {
	v := firstVector(t)
	// Independently computed with node:crypto hkdfSync and createHmac.
	checkExchange(t, v.transcript(t), v.transcript(t), []byte{0, 0xff, 0x80},
		"5d6e68de2a2a10a705d9a36173bcad75c56346a132c95407ae76e1db26683f84",
		"ac64576e1fd179d4b708512a563cb8d7bb25c641ece0f88cdeb3ee34c9be6785", v.Ke)
}

func TestRejectsInvalidConfirmations(t *testing.T) {
	v := firstVector(t)
	cA, cB := decode(t, v.CA), decode(t, v.CB)
	tampered := func(proof []byte) []byte {
		b := slices.Clone(proof)
		b[len(b)-1] ^= 1
		return b
	}
	for _, tc := range []struct {
		name      string
		aad, a, b []byte
	}{
		{"missing", nil, nil, nil},
		{"truncated", nil, cA[:31], cB[:31]},
		{"extended", nil, append(slices.Clone(cA), 0), append(slices.Clone(cB), 0)},
		{"tampered", nil, tampered(cA), tampered(cB)},
		{"reflected", nil, cB, cA},
		{"changed-aad", []byte{0}, cA, cB},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, b := v.transcript(t), v.transcript(t)
			if proof, key, err := b.respond(tc.aad, tc.a); !errors.Is(err, ErrConfirmation) || proof != nil || key != nil {
				t.Fatal("B accepted invalid proof or released material")
			}
			_, pending, err := a.initiate(tc.aad)
			if err != nil {
				t.Fatal(err)
			}
			if key, err := pending.Confirm(tc.b); !errors.Is(err, ErrConfirmation) || key != nil {
				t.Fatal("A accepted invalid proof")
			}
			if key, err := pending.Confirm(cB); !errors.Is(err, ErrExchange) || key != nil {
				t.Fatal("A reused an exchange after invalid proof")
			}
		})
	}
}

func TestSecretsArePrivateAndDisposable(t *testing.T) {
	v := firstVector(t)
	tx := v.transcript(t)
	raw := *tx.slot.Load()
	assertPrivate(t, tx)
	cA, p, err := tx.initiate(nil)
	if err != nil {
		t.Fatal(err)
	}
	assertPrivate(t, p)
	state := p.slot.Load()
	if !p.Destroy() || p.Destroy() {
		t.Fatal("pending confirmation must retire exactly once")
	}
	for _, b := range [][]byte{raw, state.ke, state.expected} {
		if !bytes.Equal(b, make([]byte, len(b))) {
			t.Fatal("secret buffer survived disposal")
		}
	}
	if key, err := p.Confirm(decode(t, v.CB)); !errors.Is(err, ErrExchange) || key != nil {
		t.Fatal("cancelled confirmation released a key")
	}
	_, key, err := v.transcript(t).respond(nil, cA)
	if err != nil {
		t.Fatal(err)
	}
	assertPrivate(t, key)
	tx = v.transcript(t)
	tx.Destroy()
	if _, _, err := tx.initiate(nil); !errors.Is(err, ErrTranscript) {
		t.Fatal("destroyed transcript accepted")
	}
}

func TestConfirmationsBindIdentityBoundaries(t *testing.T) {
	v := firstVector(t)
	v.IdentityA, v.IdentityB = "serverc", "lient"
	if _, _, err := v.transcript(t).respond(nil, decode(t, v.CA)); !errors.Is(err, ErrConfirmation) {
		t.Fatal("B accepted a proof from a different transcript")
	}
	_, pending, err := v.transcript(t).initiate(nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pending.Confirm(decode(t, v.CB)); !errors.Is(err, ErrConfirmation) {
		t.Fatal("A accepted a proof from a different transcript")
	}
}

func assertPrivate(t *testing.T, value any) {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil || string(raw) != "{}" {
		t.Fatal("serialized sensitive state")
	}
	for _, format := range []string{"%v", "%+v", "%#v", "%x", "%s"} {
		if fmt.Sprintf(format, value) != "[spake2]" {
			t.Fatal("formatted sensitive state")
		}
	}
}

func TestCopiesShareOneConfirmation(t *testing.T) {
	v := firstVector(t)
	tx := v.transcript(t)
	alias := *tx
	_, pending, err := tx.initiate(nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := alias.initiate(nil); !errors.Is(err, ErrTranscript) {
		t.Fatal("reused transcript through a copy")
	}
	cB := decode(t, v.CB)
	results := make(chan *SharedKey, 2)
	for range 2 {
		copyOfPending := *pending
		go func() {
			key, err := copyOfPending.Confirm(cB)
			if err != nil && !errors.Is(err, ErrExchange) {
				t.Error(err)
			}
			results <- key
		}()
	}
	var keys int
	for range 2 {
		if key := <-results; key != nil {
			keys++
			duplicate := *key
			key.Destroy()
			if duplicate.TakeBytes() != nil {
				t.Fatal("destroyed key revived through a copy")
			}
		}
	}
	if keys != 1 {
		t.Fatalf("released %d keys, want exactly one", keys)
	}
}

func TestZeroValuesFailClosed(t *testing.T) {
	if _, _, err := new(transcript).initiate(nil); !errors.Is(err, ErrTranscript) {
		t.Fatal("empty transcript accepted")
	}
	if key, err := new(Pending).Confirm(nil); key != nil || !errors.Is(err, ErrExchange) {
		t.Fatal("empty pending confirmation released a key")
	}
	if new(SharedKey).TakeBytes() != nil {
		t.Fatal("empty key contains material")
	}
}
