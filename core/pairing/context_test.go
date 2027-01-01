package pairing

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"strings"
	"testing"

	"github.com/windshare/windshare/core/networkendpoint"
)

func contextForCode(t *testing.T, service, digits string) Context {
	t.Helper()
	code, err := ParseCode(digits)
	if err != nil {
		t.Fatal(err)
	}
	ctx, err := NewContext(service, code.Slot())
	if err != nil {
		t.Fatal(err)
	}
	return ctx
}

func TestContextBindsOnlyPublicInputs(t *testing.T) {
	const service = "https://example.org/team/pair"
	const digits = "042193605"
	ctx := contextForCode(t, service, digits)
	alias := contextForCode(t, "wss://EXAMPLE.org:443/%74eam/pair/", "042000000")
	if ctx != alias || ctx.Slot().Digits() != "042" || ctx.Endpoint().BaseURL != service {
		t.Fatal("equivalent public inputs must share a context")
	}
	if bytes.Equal(ctx.WSalt(), ctx.ConfirmationAAD()) {
		t.Fatal("w derivation and key confirmation must use separate domains")
	}
	for name, other := range map[string]Context{
		"slot":  contextForCode(t, service, "043193605"),
		"mount": contextForCode(t, "https://example.org/Team/pair", digits),
		"host":  contextForCode(t, "https://other.org/team/pair", digits),
		"port":  contextForCode(t, "https://example.org:8443/team/pair", digits),
	} {
		if bytes.Equal(ctx.WSalt(), other.WSalt()) || bytes.Equal(ctx.ConfirmationAAD(), other.ConfirmationAAD()) {
			t.Errorf("%s change must affect both public inputs", name)
		}
	}
}

func TestContextRetryOwnsItsBuffers(t *testing.T) {
	const service = "https://example.org/"
	ctx := contextForCode(t, service+strings.Repeat("x", 1<<14), "000000000")
	salt, aad := ctx.WSalt(), ctx.ConfirmationAAD()
	if len(salt) != sha256.Size || len(aad) != sha256.Size {
		t.Fatal("long mounts must still produce fixed-width inputs")
	}
	clear(salt)
	clear(aad)
	if bytes.Equal(salt, ctx.WSalt()) || bytes.Equal(aad, ctx.ConfirmationAAD()) {
		t.Fatal("clearing one attempt mutated the reusable context")
	}
}

func TestContextRejectsMissingSlotAndInvalidService(t *testing.T) {
	if _, err := NewContext("https://example.org", Slot{}); !errors.Is(err, ErrInvalidSlot) {
		t.Fatal("missing slot accepted")
	}
	slot, err := ParseSlot("000")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewContext("https://example.org/pair?route=west", slot); !errors.Is(err, networkendpoint.ErrInvalid) {
		t.Fatal("ambiguous service accepted")
	}
}
