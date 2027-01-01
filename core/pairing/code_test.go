package pairing

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
)

func TestAssignedSlot(t *testing.T) {
	for _, raw := range []string{"", "42", "0042", " 42", "0-2", "４", "04a"} {
		if _, err := ParseSlot(raw); !errors.Is(err, ErrInvalidSlot) {
			t.Errorf("ParseSlot(%q) = %v", raw, err)
		}
	}
	if code, err := NewCode(Slot{}); !errors.Is(err, ErrInvalidSlot) || code.Display() != "" {
		t.Fatal("unassigned slot produced a code")
	}
	slot, err := ParseSlot("000")
	if err != nil {
		t.Fatal(err)
	}
	code, err := NewCode(slot)
	if err != nil || code.Slot() != slot || len(code.Secret().Digits()) != secretDigits {
		t.Fatalf("create code: %v", err)
	}
	if parsed, err := ParseCode(code.Display()); err != nil || parsed != code {
		t.Fatal("generated code did not round-trip")
	}
}

func TestSecretRange(t *testing.T) {
	slot, err := ParseSlot("042")
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		random []byte
		want   string
	}{
		{[]byte{0, 0, 0}, "000000"},
		{[]byte{0x0f, 0x42, 0x3f}, "999999"},
		// 1,000,000 must be resampled, never reduced modulo the secret space.
		{[]byte{0x0f, 0x42, 0x40, 0, 0, 1}, "000001"},
	} {
		code, err := newCode(slot, bytes.NewReader(test.random))
		if err != nil || code.Secret().Digits() != test.want {
			t.Errorf("wrong secret for fixture %x: %v", test.random, err)
		}
	}
	if code, err := newCode(slot, bytes.NewReader(nil)); !errors.Is(err, io.EOF) || code != (Code{}) {
		t.Fatal("failed entropy source produced a code")
	}
}

func TestCredentialsRequireExplicitDisplay(t *testing.T) {
	code, err := ParseCode("042 193 605")
	if err != nil {
		t.Fatal(err)
	}
	if code.Slot().Digits() != "042" || code.Secret().Digits() != "193605" ||
		code.Digits() != "042193605" || code.Display() != "042 193 605" {
		t.Fatal("incorrect split or display of pairing credential")
	}
	var logged bytes.Buffer
	options := &slog.HandlerOptions{ReplaceAttr: func(_ []string, attr slog.Attr) slog.Attr {
		if attr.Key == slog.TimeKey {
			return slog.Attr{}
		}
		return attr
	}}
	for _, value := range []any{code, code.Secret(), &code} {
		fmt.Fprintf(&logged, "%v %+v %#v %s %q %x", value, value, value, value, value, value)
		if err := json.NewEncoder(&logged).Encode(value); err != nil {
			t.Fatal(err)
		}
		slog.New(slog.NewJSONHandler(&logged, options)).Info("test", "credential", value)
		slog.New(slog.NewTextHandler(&logged, options)).Info("test", "credential", value)
	}
	_, err = ParseCode(code.Digits() + "x")
	if !errors.Is(err, ErrInvalidCode) {
		t.Fatal("unexpected parse result")
	}
	logged.WriteString(err.Error())
	for _, exposed := range []string{"193605", "193 605", "313933363035"} {
		if strings.Contains(logged.String(), exposed) {
			t.Fatal("credential leaked through diagnostics")
		}
	}
}
