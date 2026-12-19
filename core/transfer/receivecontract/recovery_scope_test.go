package receivecontract

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"testing"

	"github.com/windshare/windshare/core/link"
)

func TestConfirmedRelayEquivalentsNeverChangeOriginalHints(t *testing.T) {
	url, err := link.NewSenderAuthenticated(bytes.Repeat([]byte{'s'}, link.ReadSecretBytes), make(ed25519.PublicKey, ed25519.PublicKeySize), []string{"https://one.example"})
	if err != nil {
		t.Fatal(err)
	}
	alias := url
	alias.Relays, alias.NodeAliases = nil, []string{"west"}
	both := url
	both.NodeAliases = alias.NodeAliases
	wider := both
	wider.Relays = []string{"https://one.example", "https://two.example"}
	other := url
	other.ReadSecret = make([]byte, link.ReadSecretBytes)
	for _, current := range []link.Link{alias, url} {
		original := NewRecoveryScope(current)
		confirmed := original.WithConfirmedRelays(current, url.Relays, alias.NodeAliases)
		if original.Covers(NewRecoveryScope(both)) || !confirmed.Covers(NewRecoveryScope(both)) {
			t.Fatal("equivalence must apply only to the confirmed round")
		}
		if confirmed.Covers(NewRecoveryScope(wider)) || confirmed.Covers(NewRecoveryScope(other)) {
			t.Fatal("a different relay or capability was covered")
		}
		if confirmed.WithConfirmedRelays(other, url.Relays, alias.NodeAliases).Covers(NewRecoveryScope(both)) {
			t.Fatal("another round inherited previous evidence")
		}
		before, err := original.MarshalText()
		if err != nil {
			t.Fatal(err)
		}
		after, err := confirmed.MarshalText()
		if err != nil || !bytes.Equal(before, after) {
			t.Fatal("transient equivalence changed the stored task")
		}
	}
}

func TestRecoveryScopeRequiresOriginalCandidatesAndCapability(t *testing.T) {
	original, err := link.NewSenderAuthenticated(bytes.Repeat([]byte{'s'}, link.ReadSecretBytes), make(ed25519.PublicKey, ed25519.PublicKeySize), []string{"https://one.example", "https://two.example"})
	if err != nil {
		t.Fatal(err)
	}
	original.NodeAliases = []string{"west"}
	encoded, err := json.Marshal(NewRecoveryScope(original))
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range [][]byte{original.ReadSecret, []byte(original.ShareID), []byte("one.example"), []byte("west")} {
		if bytes.Contains(encoded, secret) {
			t.Fatal("exposed link material")
		}
	}
	var saved RecoveryScope
	if err := json.Unmarshal(encoded, &saved); err != nil {
		t.Fatal(err)
	}

	current := original
	current.Relays = []string{"https://two.example", "https://ONE.example:443/", "https://extra.example"}
	if !NewRecoveryScope(current).Covers(saved) {
		t.Fatal("equivalent or additional routes blocked cleanup")
	}
	current.NodeAliases = nil
	if NewRecoveryScope(current).Covers(saved) {
		t.Fatal("omitted alias authorized cleanup")
	}
	current = original
	current.Relays = current.Relays[:1]
	if narrowed := NewRecoveryScope(current); narrowed.Covers(saved) || !narrowed.SameShare(saved) {
		t.Fatal("relay scope and authenticated share identity were conflated")
	}
	current = original
	current.ReadSecret = make([]byte, link.ReadSecretBytes)
	if NewRecoveryScope(current).SameShare(saved) || saved.Covers(RecoveryScope{}) || (RecoveryScope{}).Covers(RecoveryScope{}) {
		t.Fatal("unverified capability authorized cleanup")
	}
}
