package pairing

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/windshare/windshare/core/internal/testvec"
)

func TestDeriveW(t *testing.T) {
	file, err := testvec.Load("../testvectors/pairing-derive.json")
	if err != nil {
		t.Fatal(err)
	}
	if file.Kind != "pairing-derive" || len(file.Cases) == 0 {
		t.Fatal("missing pairing derivation vectors")
	}
	for _, tc := range file.Cases {
		t.Run(tc.Name, func(t *testing.T) {
			var v struct{ Service, Code, WBigEndian string }
			if err := tc.Decode(&v); err != nil {
				t.Fatal(err)
			}
			code, err := ParseCode(v.Code)
			if err != nil {
				t.Fatal(err)
			}
			ctx, err := NewContext(v.Service, code.Slot())
			if err != nil {
				t.Fatal(err)
			}
			w, err := deriveW(ctx, code)
			if err != nil {
				t.Fatal(err)
			}
			defer w.destroy()
			for range 2 {
				encoded := w.transcriptBytes()
				if hex.EncodeToString(encoded) != v.WBigEndian {
					t.Fatal("unexpected transcript scalar")
				}
				clear(encoded)
			}
			if b, err := json.Marshal(w); err != nil || string(b) != "{}" {
				t.Fatal("password scalar serialized")
			}
			if fmt.Sprintf("%#v", w) != "[pairing scalar]" || fmt.Sprint(&w) != "[pairing scalar]" {
				t.Fatal("password scalar not redacted")
			}
			checkConcurrentDestruction(t, w, v.WBigEndian)
		})
	}
}

func checkConcurrentDestruction(t *testing.T, w passwordScalar, expected string) {
	t.Helper()
	var wg sync.WaitGroup
	wg.Go(w.destroy)
	encoded := w.transcriptBytes()
	wg.Wait()
	if encoded != nil && hex.EncodeToString(encoded) != expected {
		t.Fatal("partial scalar escaped during destruction")
	}
	if w.transcriptBytes() != nil {
		t.Fatal("scalar copy survived destruction")
	}
}

func TestDeriveWRejectsUnboundCode(t *testing.T) {
	ctx := contextForCode(t, "https://example.org", "042000000")
	other, err := ParseCode("043000000")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		ctx  Context
		code Code
	}{
		{Context{}, Code{}},
		{Context{}, other},
		{ctx, Code{}},
		{ctx, Code{slot: ctx.Slot()}},
		{ctx, other},
	} {
		if w, err := deriveW(tc.ctx, tc.code); !errors.Is(err, ErrInvalidCode) || w.transcriptBytes() != nil {
			t.Fatal("accepted missing or mismatched credentials")
		}
	}
}
