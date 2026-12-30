package relayconfig

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/windshare/windshare/engine/relayprofile"
)

// A reader that fails (for example a directory passed as the import file) is
// an unreadable source, not an invalid document.
func TestDecodeKeepsReadFailuresDistinctFromInvalidConfiguration(t *testing.T) {
	readFailure := errors.New("read failure")
	for name, reader := range map[string]io.Reader{
		"immediate":  iotest.ErrReader(readFailure),
		"after data": io.MultiReader(strings.NewReader(`{"profiles":[`), iotest.ErrReader(readFailure)),
	} {
		_, err := Decode(reader)
		if !errors.Is(err, readFailure) || errors.Is(err, ErrConfig) {
			t.Fatalf("%s: read failure result=%v", name, err)
		}
		if _, ok := ValidationDiagnostic(err); ok {
			t.Fatalf("%s: read failure produced a validation diagnostic", name)
		}
	}
}

func TestDecodeRejectsIncompleteAmbiguousAndOversizedConfiguration(t *testing.T) {
	for _, input := range []string{
		"", "null", `{}`, `{"relay":[]}`,
		`{"profiles":[{"url":"https://relay.example","access_key":"secret","typo":1}]}`,
		`{"profiles":[{"url":"https://relay.example"}]} {}`,
		`{"profiles":[{"url":"https://relay.example"},{"url":"wss://RELAY.example:443/"}]}`,
		`{"profiles":[{"url":"https://relay.example?share_id=existing"}]}`,
		`{"profiles":[{"url":"https://relay.example","access_key":"secret\nheader"}]}`,
		`{"profiles":[{"url":"https://relay.example"}]}` + strings.Repeat(" ", maxConfigBytes),
	} {
		if _, err := Decode(strings.NewReader(input)); !errors.Is(err, ErrConfig) {
			t.Fatalf("invalid configuration result=%v", err)
		}
	}
}

func TestSavedCandidatesAndExplicitSelectionKeepAuthorityBoundToAddress(t *testing.T) {
	saved, err := Decode(strings.NewReader(`{"profiles":[
		{"url":"https://one.example?route=one","access_key":"one-token"},
		{"url":"https://two.example","access_key":"two-token"}
	]}`))
	if err != nil {
		t.Fatal(err)
	}
	saved.SelectionOrder = []string{"https://one.example?route=one", "https://two.example"}
	selected, err := SelectRelays(saved, nil)
	if err != nil || !reflect.DeepEqual(selected, saved.Profiles) {
		t.Fatal("saved selection was not preserved")
	}
	selected[0].AccessKey = "changed"
	if saved.Profiles[0].AccessKey != "one-token" {
		t.Fatal("selection borrowed mutable caller storage")
	}
	selected, err = SelectRelays(saved, []string{"wss://TWO.example:443/", "https://other.example", "https://one.example?route=other"})
	if err != nil || len(selected) != 3 || selected[0].AccessKey != "two-token" ||
		selected[1].AccessKey != "" || selected[2].AccessKey != "" {
		t.Fatal("override moved registration authority across addresses")
	}
	selected, err = SelectRelays(Config{}, nil)
	if !errors.Is(err, ErrConfig) || len(selected) != 0 {
		t.Fatal("unconfigured relay silently fell back")
	}
	selected, err = SelectRelays(saved, []string{"https://two.example", "wss://two.example:443/"})
	if err != nil || len(selected) != 1 || selected[0].AccessKey != "two-token" {
		t.Fatal("equivalent explicit candidates were not deduplicated")
	}
	if _, err := SelectRelays(saved, []string{"invalid"}); !errors.Is(err, ErrRelayURL) {
		t.Fatalf("invalid override: %v", err)
	}
}

func TestSelectRelaysDistinguishesInvalidAddressesFromMissingConfiguration(t *testing.T) {
	const canary = "canary-secret-7f3a"
	valid := Config{SelectionOrder: []string{"https://relay.example"}}
	for _, test := range []struct {
		name     string
		config   Config
		override []string
	}{
		{name: "bad override", config: valid, override: []string{"ftp://" + canary + ".example"}},
		{name: "empty override string", config: valid, override: []string{""}},
		{name: "bad saved profile", config: Config{
			Profiles:       []relayprofile.Candidate{{PublicURL: "https://user:" + canary + "@relay.example", AccessKey: canary}},
			SelectionOrder: []string{"https://relay.example"},
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := SelectRelays(test.config, test.override)
			if errors.Is(err, ErrConfig) || !errors.Is(err, ErrRelayURL) {
				t.Fatalf("want only ErrRelayURL, got %v", err)
			}
			if text := err.Error(); strings.Contains(text, canary) || strings.Contains(text, ErrConfig.Error()) ||
				!strings.HasPrefix(text, ErrRelayURL.Error()+": ") {
				t.Fatalf("unexpected diagnostic text %q", text)
			}
		})
	}
	if _, err := SelectRelays(Config{}, nil); !errors.Is(err, ErrConfig) || errors.Is(err, ErrRelayURL) {
		t.Fatalf("missing list should match only ErrConfig: %v", err)
	}
}

func TestSelectRelaysReportsInvalidCopiedAddresses(t *testing.T) {
	saved, err := Decode(strings.NewReader(`{"profiles":[{"url":"https://relay.example"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name    string
		address string
		want    string
	}{
		{name: "leading space", address: " https://relay.example", want: "whitespace or invisible spacing"},
		{name: "trailing newline", address: "https://relay.example\n", want: "whitespace or invisible spacing"},
		{name: "bom prefix", address: "\ufeffhttps://relay.example", want: "whitespace or invisible spacing"},
		{name: "missing scheme", address: "not-a-relay", want: "not an accepted relay address"},
		{name: "unsupported scheme", address: "ftp://relay.example", want: "not an accepted relay address"},
		{name: "credentials", address: "https://user:secret@relay.example", want: "not an accepted relay address"},
		{name: "interior tab", address: "https://relay.example/a\tb", want: "whitespace or invisible spacing"},
		{name: "space in host", address: "https://my relay.example", want: "whitespace or invisible spacing"},
		{name: "space in path", address: "https://relay.example/a b", want: "whitespace or invisible spacing"},
		{name: "invalid port with escaped path space", address: "https://relay.example:65536/a%20b", want: "port must be between 1 and 65535"},
		{name: "invalid scheme with escaped path spacing", address: "ftp://relay.example/a%C2%A0b", want: "not an accepted relay address"},
		{name: "control byte with escaped path space", address: "https://relay.example/a%20b\x1b", want: "not an accepted relay address"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, selectErr := SelectRelays(saved, []string{test.address}); !errors.Is(selectErr, ErrRelayURL) ||
				!strings.Contains(selectErr.Error(), test.want) {
				t.Fatalf("SelectRelays(%q)=%v", test.address, selectErr)
			}
		})
	}
	for _, address := range []string{"https://relay.example", "https://relay.example/a%20b"} {
		selected, err := SelectRelays(saved, []string{address})
		if err != nil || len(selected) != 1 || selected[0].PublicURL != address {
			t.Fatalf("valid address %q changed: selected=%v error=%v", address, selected, err)
		}
	}
	if _, err := SelectRelays(Config{}, nil); !errors.Is(err, ErrConfig) || errors.Is(err, ErrRelayURL) {
		t.Fatalf("empty selection should stay a configuration error: %v", err)
	}
}

func TestLoadDefaultsAndExplicitFileFailures(t *testing.T) {
	directory := t.TempDir()
	t.Setenv("APPDATA", directory)
	t.Setenv("XDG_CONFIG_HOME", directory)
	if runtime.GOOS == "darwin" {
		t.Setenv("HOME", directory)
	}
	t.Setenv(ConfigFileEnvironment, "")
	if err := os.Unsetenv(ConfigFileEnvironment); err != nil {
		t.Fatal(err)
	}
	if candidates, err := Load(); err != nil || len(candidates.Profiles) != 0 {
		t.Fatalf("missing default=%v", err)
	}
	base, err := os.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(base, "windshare", "config.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"profiles":[{"url":"https://saved.example","access_key":"saved-token"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		candidates, err := Load()
		if err != nil || len(candidates.Profiles) != 1 || candidates.Profiles[0].AccessKey != "saved-token" {
			t.Fatal("saved configuration was not reusable")
		}
	}
	t.Setenv(ConfigFileEnvironment, filepath.Join(directory, "missing.json"))
	if _, err := Load(); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("explicit missing config silently fell back: %v", err)
	}
	t.Setenv(ConfigFileEnvironment, path)
	if err := os.WriteFile(path, []byte("corrupted"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(); !errors.Is(err, ErrConfig) {
		t.Fatalf("corrupt config silently fell back: %v", err)
	}
}

func TestBootstrapNodesRequireStrictPublicHTTPSOrigins(t *testing.T) {
	valid := `{"profiles":[],"bootstrap_nodes":["https://cn1.ourworld.top","https://us1.windshare.cc/","https://1.1.1.1:8443/"]}`
	cfg, err := Decode(strings.NewReader(valid))
	if err != nil || len(cfg.BootstrapNodes) != 3 {
		t.Fatalf("valid bootstrap_nodes rejected: %v %v", cfg.BootstrapNodes, err)
	}
	for _, seed := range []string{
		"https://cn1.ourworld.top/subpath",
		"https://127.1",
		"https://cn1.ourworld.top?",
		"https://cn1.ourworld.top#",
		"https://cn1.ourworld.top:0",
		"https://cn1.ourworld.top:65536",
		"https://cn1.ourworld.top:",
		"https://..",
	} {
		raw := `{"profiles":[],"bootstrap_nodes":["` + seed + `"]}`
		if _, err := Decode(strings.NewReader(raw)); !errors.Is(err, ErrConfig) {
			t.Fatalf("invalid bootstrap node %q accepted: %v", seed, err)
		}
	}
}
