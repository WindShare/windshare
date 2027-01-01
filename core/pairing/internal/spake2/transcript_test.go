package spake2

import (
	"bytes"
	"errors"
	"testing"
)

func TestTranscriptEncodesOwnedOctets(t *testing.T) {
	point := bytes.Repeat([]byte{0xa5}, 32)
	a := party{Identity: make([]byte, 256), PublicPoint: point}
	b := party{PublicPoint: point}
	w := make([]byte, scalarBytes)
	w[len(w)-1] = 1
	tt, err := newTranscript(a, b, point, w)
	if err != nil {
		t.Fatal(err)
	}
	clear(point)
	clear(w)
	raw := tt.take()
	if !bytes.Equal(raw[:lengthBytes], []byte{0, 1, 0, 0, 0, 0, 0, 0}) ||
		!bytes.Contains(raw, bytes.Repeat([]byte{0xa5}, 32)) ||
		raw[len(raw)-1] != 1 {
		t.Fatal("lost byte order, leading zeros or input ownership")
	}
}

func TestTranscriptRejectsInvalidWidths(t *testing.T) {
	point := make([]byte, 32)
	participant := party{PublicPoint: point}
	for _, n := range []int{0, 31, 33} {
		wrong := make([]byte, n)
		if _, err := newTranscript(participant, participant, point, wrong); !errors.Is(err, ErrTranscript) {
			t.Fatal("accepted incorrect scalar width")
		}
		if _, err := newTranscript(participant, participant, wrong, point); !errors.Is(err, ErrTranscript) {
			t.Fatal("accepted inconsistent point widths")
		}
	}
	if _, err := newTranscript(party{}, party{}, nil, point); !errors.Is(err, ErrTranscript) {
		t.Fatal("accepted missing points")
	}
}

func TestAADLimit(t *testing.T) {
	v := firstVector(t)
	aad := make([]byte, 8176)
	proof, pending, err := v.transcript(t).initiate(aad)
	if err != nil {
		t.Fatal(err)
	}
	pending.Destroy()
	if _, _, err := v.transcript(t).respond(aad, proof); err != nil {
		t.Fatal(err)
	}
	tooLong := append(aad, 0)
	if _, _, err := v.transcript(t).initiate(tooLong); !errors.Is(err, ErrTranscript) {
		t.Fatal("A accepted oversized AAD")
	}
	if _, _, err := v.transcript(t).respond(tooLong, proof); !errors.Is(err, ErrTranscript) {
		t.Fatal("B accepted oversized AAD")
	}
}
