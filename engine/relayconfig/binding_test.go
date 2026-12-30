package relayconfig

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/windshare/windshare/engine/relayprofile"
)

func TestEverySettingsSourceSuspendsUnconfirmedMounts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	t.Setenv(ConfigFileEnvironment, path)
	store := FileStore{Path: path}
	const ambiguous = "https://relay.example/é%2Fx?route=canary"
	const previous = "https://relay.example/%C3%A9/x?route=canary"
	for _, tc := range []struct {
		profile, active, key string
		kind                 MountRepairKind
	}{
		{ambiguous, ambiguous, "canary", RepairCredential},
		{ambiguous, previous, "", RepairCredential},
		{previous, ambiguous, "canary", RepairSelection},
	} {
		data := []byte(`{"profiles":[{"url":"` + tc.profile + `","access_key":"` + tc.key + `"}],"active_relays":["` + tc.active + `"]}`)
		if err := os.WriteFile(path, data, privateFileMode); err != nil {
			t.Fatal(err)
		}
		for _, load := range []func() (Config, error){
			func() (Config, error) { return Decode(bytes.NewReader(data)) }, Load, Inspect, store.Load,
		} {
			config, err := load()
			repairs := config.MountRepairs()
			if err != nil || len(repairs) != 1 || !repairs[0].Selected || repairs[0].Kind != tc.kind ||
				repairs[0].Confirmation != ConfirmationAvailable || repairs[0].Previous == "" ||
				strings.Contains(repairs[0].Address+repairs[0].Previous, "canary") || len(config.Inventory().Enabled) != 0 ||
				!slices.Equal(config.SelectionOrder, []string{tc.active}) || config.ReservedSlots() != 1 {
				t.Fatalf("did not isolate %s: %v", tc.kind, err)
			}
			if err := (PreferenceEdit{Action: "confirm-previous", Value: repairs[0].Reference}).Apply(&config); err != nil {
				t.Fatal(err)
			}
			selected, err := SelectRelays(config, nil)
			if err != nil || len(selected) != 1 || selected[0].PublicURL != previous || selected[0].AccessKey != tc.key {
				t.Fatalf("failed to restore the original authorized mount for %s: %v", tc.kind, err)
			}
		}
		if after, err := os.ReadFile(path); err != nil || !bytes.Equal(data, after) {
			t.Fatal("reading ambiguous settings modified them", err)
		}
	}
}

func TestExplicitMountsKeepTheirOwnCredentials(t *testing.T) {
	const raw = "https://relay.example/é%2Fx?route=a%2fb"
	const previous = "https://relay.example/%C3%A9/x?route=a%2fb"
	const separate = "https://relay.example/%C3%A9%2Fx?route=a%2fb"
	for _, active := range []string{"https://relay.example/é/x?route=a%2fb", previous} {
		store := FileStore{Path: filepath.Join(t.TempDir(), "config.json")}
		data := []byte(`{"profiles":[{"url":"` + previous + `","access_key":"old"},{"url":"` + separate + `","access_key":"other"}],"active_relays":["` + active + `"]}`)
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
				if tc.address == "" && selected[0].PublicURL != active {
					t.Fatal("default target changed")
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
	if err != nil || !slices.Equal(c.SelectionOrder, []string{wire}) || c.Profiles[0].PublicURL != wire {
		t.Fatal("committed selection did not use the explicit mount", err)
	}
	saved, err := Decode(bytes.NewReader(data))
	if err != nil || !slices.Equal(saved.SelectionOrder, []string{wire}) || saved.Profiles[0].PublicURL != wire ||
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

func TestStoredMountDoesNotRepairForbiddenInput(t *testing.T) {
	for _, path := range []string{"/é %2Fx", "/é\\%2Fx", "/é%2Fx#fragment", "/é%ZZ"} {
		raw := "https://relay.example" + path
		if _, err := Encode(Config{Profiles: []relayprofile.Candidate{{PublicURL: raw}}}); !errors.Is(err, ErrRelayURL) {
			t.Errorf("invalid record was repaired: %q", raw)
		}
	}
}

func TestPairingRevisionTracksAuthorityIndependentlyOfSettingsSpelling(t *testing.T) {
	const address = "https://relay.example/文件?route=one"
	config := Config{Profiles: []relayprofile.Candidate{{PublicURL: address, AccessKey: "original"}}}
	initial := config.RelayRevision(address)
	config.Profiles[0].PublicURL = "wss://RELAY.example:443/%E6%96%87%E4%BB%B6/?route=one"
	if config.RelayRevision(address) != initial {
		t.Fatal("equivalent spelling invalidated approval")
	}
	for _, change := range []func(*relayprofile.Candidate){
		func(p *relayprofile.Candidate) { p.AccessKey = "replacement" },
		func(p *relayprofile.Candidate) { p.PublicURL = "https://relay.example/文件?route=two" },
		func(p *relayprofile.Candidate) { p.Role = relayprofile.Owner },
		func(p *relayprofile.Candidate) { p.Node.NodeKey = "different" },
		func(p *relayprofile.Candidate) { p.ConsoleURL = "https://console.example" },
		func(p *relayprofile.Candidate) { p.OfferedFrontend = "https://front.example" },
		func(p *relayprofile.Candidate) { p.ManagedTurn = true },
	} {
		changed := config.Profiles[0]
		change(&changed)
		next := Config{Profiles: []relayprofile.Candidate{changed}}
		if next.RelayRevision(changed.PublicURL) == initial || next.RelayRevision(address) == initial {
			t.Fatal("changed profile retained approval")
		}
	}
}

func TestBrokenSelectionsNameOnlyTheField(t *testing.T) {
	for _, tc := range []struct{ document, field string }{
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
