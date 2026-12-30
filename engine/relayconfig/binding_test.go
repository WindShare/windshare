package relayconfig

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestStoredKeysStayOnThePreviouslyDialedMount(t *testing.T) {
	const raw = "https://relay.example/é%2Fx?route=a%2fb"
	const previous = "https://relay.example/%C3%A9/x?route=a%2fb"
	const separate = "https://relay.example/%C3%A9%2Fx?route=a%2fb"
	for _, active := range []string{raw, previous} {
		store := FileStore{Path: filepath.Join(t.TempDir(), "config.json")}
		data := []byte(`{"profiles":[{"url":"` + raw + `","access_key":"old"},{"url":"` + separate + `","access_key":"other"}],"active_relays":["` + active + `"]}`)
		if err := os.WriteFile(store.Path, data, privateFileMode); err != nil {
			t.Fatal(err)
		}
		config, err := store.Load()
		if err != nil {
			t.Fatal(err)
		}
		if after, err := os.ReadFile(store.Path); err != nil || !bytes.Equal(data, after) {
			t.Fatal("loading settings must not rewrite them", err)
		}
		check := func(saved Config) {
			t.Helper()
			for _, tc := range []struct{ address, wantKey string }{
				{"", "old"}, {previous, "old"}, {raw, "other"}, {separate, "other"},
				{"https://relay.example/é%2Fx?route=b", ""}, {"https://unrelated.example", ""},
			} {
				var override []string
				if tc.address != "" {
					override = []string{tc.address}
				}
				selected, err := SelectRelays(saved, override)
				if err != nil || len(selected) != 1 || selected[0].AccessKey != tc.wantKey {
					t.Fatalf("incorrect credential selection for %q: %v", tc.address, err)
				}
				if tc.address == "" && selected[0].PublicURL != previous {
					t.Fatal("default target changed on upgrade")
				}
			}
		}
		check(config)
		if err := store.Replace(config); err != nil {
			t.Fatal(err)
		}
		reloaded, err := store.Load()
		if err != nil || config.SettingsRevision() != reloaded.SettingsRevision() {
			t.Fatal("rewriting changed the settings revision", err)
		}
		check(reloaded)
	}
}

func TestNewCredentialsPersistAnUnambiguousMount(t *testing.T) {
	const raw = "https://relay.example/é%2fx?route=a%2fb"
	const wire = "https://relay.example/%C3%A9%2fx?route=a%2fb"
	c := emptyConfig()
	c, err := c.ReplaceIdentity(c.CredentialProfile(raw, "new"))
	if err != nil {
		t.Fatal(err)
	}
	data, err := Encode(c)
	if err != nil || !slices.Equal(c.ActiveRelays, []string{raw}) {
		t.Fatal("encoding mutated the active selection", err)
	}
	saved, err := Decode(bytes.NewReader(data))
	if err != nil || !slices.Equal(saved.ActiveRelays, []string{wire}) || saved.Profiles[0].PublicURL != wire ||
		c.RelayRevision(raw) != saved.RelayRevision(wire) {
		t.Fatal("saved target or pairing revision changed", err)
	}
	for _, address := range []string{raw, wire, "https://relay.example/é/x?route=a%2fb"} {
		selected, err := SelectRelays(saved, []string{address})
		if err != nil || len(selected) != 1 || (selected[0].AccessKey == "new") != (address == raw || address == wire) {
			t.Fatalf("wrong key binding for %q: %v", address, err)
		}
	}
}

func TestStoredMountRecoveryDoesNotRepairForbiddenInput(t *testing.T) {
	for _, path := range []string{"/é %2Fx", "/é\\%2Fx", "/é%2Fx#fragment", "/é%ZZ"} {
		raw := "https://relay.example" + path
		if RestoreRelayBase(raw) != raw || ValidateRelayURL(raw) == nil {
			t.Errorf("invalid record was repaired: %q", raw)
		}
	}
}

func TestAmbiguousImportAndBrokenSelectionsNameOnlyTheField(t *testing.T) {
	for _, tc := range []struct{ document, field string }{
		{`{"profiles":[{"url":"https://relay.example/é%2Fx?token=canary","access_key":"canary"}]}`, "profiles[0].url"},
		{`{"profiles":[],"active_relays":["https://relay.example/?token=canary"]}`, "active_relays[0]"},
		{`{"profiles":[{"url":"https://relay.example/é %2Fx?token=canary"}]}`, "profiles[0].url"},
	} {
		_, err := Decode(strings.NewReader(tc.document))
		diagnostic, ok := ValidationDiagnostic(err)
		if !errors.Is(err, ErrConfig) || !ok || !strings.Contains(diagnostic, tc.field) || strings.Contains(diagnostic, "canary") {
			t.Fatalf("missing or unsafe repair diagnostic: %v", err)
		}
	}
}
