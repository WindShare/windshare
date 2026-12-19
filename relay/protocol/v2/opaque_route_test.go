package v2

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"
)

func TestOpaqueRouteMarshalExactCapacity(t *testing.T) {
	session := RelaySessionID{1, 2, 3, 4}
	for _, size := range []int{1, 64, 4096, MaxOpaqueCiphertextBytes} {
		payload := bytes.Repeat([]byte{byte(size%251 + 1)}, size)
		encoded, err := (OpaqueRoute{RelaySessionID: session, Ciphertext: payload}).MarshalBinary()
		if err != nil {
			t.Fatalf("size %d: MarshalBinary failed: %v", size, err)
		}
		wantLen := OpaqueRouteHeaderBytes + size
		if len(encoded) != wantLen {
			t.Fatalf("size %d: len = %d, want %d", size, len(encoded), wantLen)
		}
		if cap(encoded) != wantLen {
			t.Fatalf("size %d: cap = %d, want exact %d", size, cap(encoded), wantLen)
		}
	}
}

func TestParseOpaqueRouteHeaderMatchesParseOpaqueRoute(t *testing.T) {
	session := RelaySessionID{9, 8, 7, 6}
	for _, size := range []int{1, 17, 1024, MaxOpaqueCiphertextBytes} {
		payload := make([]byte, size)
		for i := range payload {
			payload[i] = byte(i*31 + 7)
		}
		encoded, err := (OpaqueRoute{RelaySessionID: session, Ciphertext: payload}).MarshalBinary()
		if err != nil {
			t.Fatalf("size %d: MarshalBinary failed: %v", size, err)
		}
		id, length, err := ParseOpaqueRouteHeader(encoded)
		if err != nil {
			t.Fatalf("size %d: ParseOpaqueRouteHeader failed: %v", size, err)
		}
		route, err := ParseOpaqueRoute(encoded)
		if err != nil {
			t.Fatalf("size %d: ParseOpaqueRoute failed: %v", size, err)
		}
		if id != route.RelaySessionID {
			t.Fatalf("size %d: id = %x, want %x", size, id, route.RelaySessionID)
		}
		if int(length) != len(route.Ciphertext) {
			t.Fatalf("size %d: length = %d, want %d", size, length, len(route.Ciphertext))
		}
		if !bytes.Equal(encoded[OpaqueRouteHeaderBytes:], route.Ciphertext) {
			t.Fatalf("size %d: header view payload differs from ParseOpaqueRoute", size)
		}
	}

	valid, err := (OpaqueRoute{RelaySessionID: session, Ciphertext: []byte("abc")}).MarshalBinary()
	if err != nil {
		t.Fatalf("MarshalBinary failed: %v", err)
	}

	cases := []struct {
		name  string
		input []byte
	}{
		{"empty", nil},
		{"short header", valid[:OpaqueRouteHeaderBytes-1]},
		{"wrong magic", append([]byte("WS2X"), valid[4:]...)},
		{"wrong version", func() []byte { b := bytes.Clone(valid); b[4] = WireVersion + 1; return b }()},
		{"nonzero reserved", func() []byte { b := bytes.Clone(valid); b[5] = 1; return b }()},
		{"zero session id", func() []byte { b := bytes.Clone(valid); clear(b[8 : 8+RelaySessionIDBytes]); return b }()},
		{"zero length", func() []byte {
			b := bytes.Clone(valid[:OpaqueRouteHeaderBytes])
			binary.BigEndian.PutUint32(b[8+RelaySessionIDBytes:OpaqueRouteHeaderBytes], 0)
			return b
		}()},
		{"length exceeds max", func() []byte {
			b := make([]byte, OpaqueRouteHeaderBytes+MaxOpaqueCiphertextBytes+1)
			copy(b, valid[:OpaqueRouteHeaderBytes])
			binary.BigEndian.PutUint32(b[8+RelaySessionIDBytes:OpaqueRouteHeaderBytes], MaxOpaqueCiphertextBytes+1)
			return b
		}()},
		{"trailing byte", append(bytes.Clone(valid), 0xff)},
		{"truncated payload", valid[:len(valid)-1]},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, headerErr := ParseOpaqueRouteHeader(tc.input)
			_, fullErr := ParseOpaqueRoute(tc.input)
			if !errors.Is(headerErr, ErrMalformed) {
				t.Fatalf("ParseOpaqueRouteHeader error = %v, want ErrMalformed", headerErr)
			}
			if !errors.Is(fullErr, ErrMalformed) {
				t.Fatalf("ParseOpaqueRoute error = %v, want ErrMalformed", fullErr)
			}
		})
	}
}

func BenchmarkOpaqueRouteMarshal64KiB(b *testing.B) {
	route := OpaqueRoute{
		RelaySessionID: RelaySessionID{1, 2, 3, 4},
		Ciphertext:     bytes.Repeat([]byte{0x5a}, MaxOpaqueCiphertextBytes),
	}
	b.ReportAllocs()
	b.SetBytes(int64(len(route.Ciphertext)))
	for b.Loop() {
		out, err := route.MarshalBinary()
		if err != nil || len(out) != OpaqueRouteHeaderBytes+MaxOpaqueCiphertextBytes {
			b.Fatalf("unexpected result: len=%d err=%v", len(out), err)
		}
	}
}

func BenchmarkParseOpaqueRouteHeader64KiB(b *testing.B) {
	encoded, err := (OpaqueRoute{
		RelaySessionID: RelaySessionID{1, 2, 3, 4},
		Ciphertext:     bytes.Repeat([]byte{0x5a}, MaxOpaqueCiphertextBytes),
	}).MarshalBinary()
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.SetBytes(int64(MaxOpaqueCiphertextBytes))
	for b.Loop() {
		id, length, err := ParseOpaqueRouteHeader(encoded)
		if err != nil || id == (RelaySessionID{}) || length != MaxOpaqueCiphertextBytes {
			b.Fatalf("unexpected result: len=%d err=%v", length, err)
		}
	}
}
