package link_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/windshare/windshare/core/link"
)

func TestPortableCapabilityKeepsOriginalRouteAndOwnsAuthority(t *testing.T) {
	const origin = "https://sender.example"
	const relay = "https://relay.example/a%2Fb/?token=a%2fb+~&token=b"
	full := origin + "/app/" + testShareID + "?trace=1&r=-&n=jp1&r=" +
		"https%3A%2F%2Frelay.example%2Fa%252Fb%2F%3Ftoken%3Da%252fb%2B~%26token%3Db#" + testKey
	source, err := link.Parse(full)
	if err != nil {
		t.Fatal(err)
	}
	wire, err := source.EncodePortable()
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(wire, []byte("/app")) || bytes.Contains(wire, []byte("trace")) {
		t.Fatal("portable delivery retained frontend state")
	}
	clear(source.ReadSecret)
	clear(source.PKHash)
	retained, err := link.DecodePortable(wire)
	if err != nil {
		t.Fatal(err)
	}
	clear(wire)
	attempt := retained.Clone()
	clear(attempt.ReadSecret)
	clear(attempt.PKHash)
	clear(attempt.Relays)
	clear(attempt.NodeAliases)
	want := newLink(origin, relay)
	want.NodeAliases = []string{"jp1"}
	if !reflect.DeepEqual(retained, want) {
		t.Fatal("clearing an attempt or its delivery invalidated a retry")
	}
	other, err := retained.URL("https://backup.example/prefix")
	if err != nil {
		t.Fatal(err)
	}
	reopened, err := link.Parse(other)
	if err != nil || !reflect.DeepEqual(reopened, want) {
		t.Fatalf("alternate frontend reinterpreted the original routes: %v", err)
	}
}

func TestPortableRejectsIncompleteAuthority(t *testing.T) {
	for _, test := range []struct {
		name   string
		change func(*link.Link)
		want   error
	}{
		{"suite", func(l *link.Link) { l.Suite++ }, link.ErrUnknownSuite},
		{"secret", func(l *link.Link) { l.ReadSecret = l.ReadSecret[1:] }, link.ErrMalformedFragment},
		{"hash width", func(l *link.Link) { l.PKHash = nil }, link.ErrMalformedFragment},
		{"wrong identity", func(l *link.Link) { l.PKHash[0] ^= 1 }, link.ErrKeyMismatch},
		{"malformed ID", func(l *link.Link) { l.ShareID = testKey }, link.ErrMalformedShareID},
		{"implicit origin", func(l *link.Link) { l.Relays = nil }, link.ErrMalformedLink},
		{"origin marker", func(l *link.Link) { l.Relays[0] = "-" }, link.ErrMalformedLink},
		{"compact host", func(l *link.Link) { l.Relays[0] = "relay.example" }, link.ErrMalformedLink},
		{"scheme", func(l *link.Link) { l.Relays[0] = "file://relay.example" }, link.ErrMalformedLink},
		{"query", func(l *link.Link) { l.Relays[0] += "?token=" + testKey + "&%73hare_id=x" }, link.ErrMalformedLink},
		{"invalid alias", func(l *link.Link) { l.NodeAliases = []string{"A"} }, link.ErrMalformedLink},
		{"repeated alias", func(l *link.Link) { l.NodeAliases = []string{"a", "a"} }, link.ErrMalformedLink},
		{"too many hints", func(l *link.Link) { l.NodeAliases = strings.Fields("a b c d e f g h") }, link.ErrMalformedLink},
	} {
		t.Run(test.name, func(t *testing.T) {
			capability := newLink("https://relay.example")
			test.change(&capability)
			wire, err := capability.EncodePortable()
			if !errors.Is(err, test.want) || wire != nil || strings.Contains(err.Error(), testKey) {
				t.Fatal("invalid authority produced a delivery, wrong error or leaked a credential")
			}
		})
	}
}

func TestPortableFramingAndIdentity(t *testing.T) {
	capability := newLink("https://relay.example")
	capability.NodeAliases = strings.Fields("a b c d e f g")
	wire, err := capability.EncodePortable()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := link.DecodePortable(wire); err != nil {
		t.Fatal(err)
	}
	reject := func(raw []byte, want error) {
		t.Helper()
		value, err := link.DecodePortable(raw)
		if !errors.Is(err, want) || !reflect.DeepEqual(value, link.Link{}) {
			t.Fatalf("invalid delivery of %d bytes: got %v, want %v and no capability", len(raw), err, want)
		}
	}
	for end := range wire {
		reject(wire[:end], link.ErrMalformedLink)
	}
	reject(append(slices.Clone(wire), 0), link.ErrMalformedLink)
	const idOffset = 2 + link.ReadSecretBytes + link.PKHashBytes
	for offset, want := range map[int]error{
		0: link.ErrMalformedLink, 1: link.ErrUnknownSuite,
		idOffset - 1: link.ErrKeyMismatch, idOffset: link.ErrKeyMismatch,
	} {
		bad := slices.Clone(wire)
		bad[offset] ^= 1
		reject(bad, want)
	}
}

func TestPortableByteBudget(t *testing.T) {
	capability := newLink("https://relay.example/?token=")
	prefix, err := capability.EncodePortable()
	if err != nil {
		t.Fatal(err)
	}
	capability.Relays[0] += strings.Repeat("a", link.MaximumPortableBytes-len(prefix))
	full, err := capability.EncodePortable()
	if err != nil || len(full) != link.MaximumPortableBytes {
		t.Fatalf("maximum delivery: %v", err)
	}
	got, err := link.DecodePortable(full)
	if err != nil || !slices.Equal(got.Relays, capability.Relays) {
		t.Fatalf("maximum route did not survive: %v", err)
	}
	capability.Relays[0] += "b"
	if _, err := capability.EncodePortable(); !errors.Is(err, link.ErrMalformedLink) {
		t.Fatalf("oversized delivery: %v", err)
	}
	oversized := append(full, 'b')
	lengthOffset := len(oversized) - len(capability.Relays[0]) - 2
	binary.BigEndian.PutUint16(oversized[lengthOffset:], uint16(len(capability.Relays[0])))
	if _, err := link.DecodePortable(oversized); !errors.Is(err, link.ErrMalformedLink) {
		t.Fatalf("oversized route: %v", err)
	}
}
