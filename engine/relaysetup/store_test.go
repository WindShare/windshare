package relaysetup

import (
	"crypto/sha256"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/windshare/windshare/engine/internal/statefile"
	"github.com/windshare/windshare/engine/relayconfig"
	"github.com/windshare/windshare/engine/relayprofile"
)

func TestInstallationRecordIsIndependentAndInvalidRecordsAreIgnored(t *testing.T) {
	settings := relayconfig.FileStore{Path: filepath.Join(t.TempDir(), "config.json")}
	initial := prior()
	if err := settings.Replace(initial.Config); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(settings.Path)
	store := FileStore{Settings: settings}
	pending := pendingCredential(time.Now()).onlyInstallation()
	if _, err := store.Update(t.Context(), func(snapshot *Snapshot) error { snapshot.seedInstallation(pending); return nil }); err != nil {
		t.Fatal(err)
	}
	after, _ := os.ReadFile(settings.Path)
	if string(before) != string(after) {
		t.Fatal("checkpoint rewrote settings")
	}
	journal := filepath.Join(settings.Path+".state", "setup", pending.OperationID+".json")
	if _, err := os.Stat(journal); err != nil {
		t.Fatal("operation has no independent record", err)
	}
	imported := initial.Config
	imported.FrontURL = "https://updated.example"
	if err := settings.Replace(imported); err != nil {
		t.Fatal(err)
	}
	snapshot, err := store.Load()
	if err != nil || snapshot.onlyInstallation() == nil || snapshot.onlyInstallation().OperationID != pending.OperationID ||
		snapshot.SettingsRevision() != imported.SettingsRevision() {
		t.Fatal("import lost operation or settings", snapshot, err)
	}
	if snapshot.onlyInstallation().RelayRevision == snapshot.relayRevision(pending.RelayURL) {
		t.Fatal("settings edits were excluded from revision")
	}
	if err := os.WriteFile(journal, []byte("broken checkpoint"), 0o600); err != nil {
		t.Fatal(err)
	}
	snapshot, err = store.Load()
	if err != nil || snapshot.onlyInstallation() != nil {
		t.Fatal("corrupt installation was used", err)
	}
	if config, err := settings.Load(); err != nil || config.SettingsRevision() != imported.SettingsRevision() {
		t.Fatal("workflow corruption blocked sharing settings", err)
	}
}

func TestRecoveredReceiptsStayBoundToTheOriginalMount(t *testing.T) {
	const raw = "https://private.example/é%2Fx"
	const previous = "https://private.example/%C3%A9/x"
	const wire = "https://private.example/%C3%A9%2Fx"
	for _, tc := range []struct{ stored, target, other string }{{raw, previous, wire}, {wire, wire, previous}} {
		pending := pendingCredential(time.Now()).onlyInstallation()
		pending.RelayURL = tc.stored
		store := setupFile(t, pending)
		before, err := store.Load()
		if err != nil || before.installationFor(tc.target) == nil || before.installationFor(tc.other) != nil {
			t.Fatal("interrupted enrollment changed targets", err)
		}
		queueRevocation(t, store, before.onlyInstallation())
		after, err := store.Load()
		if err != nil || after.revocationStatus(tc.target) != RevocationDue || after.revocationStatus(tc.other) != RevocationClear {
			t.Fatal("restarted revocation changed targets", err)
		}
	}
}

func TestNativeReceiptResumesOnlyWithTheOriginalProfile(t *testing.T) {
	const address = "https://private.example/文件"
	// The previous native writer hashed just this one profile in a settings
	// document. Keep the fixture independent of the current encoder.
	previous := sha256.Sum256([]byte(`{"profiles":[{"url":"https://private.example/文件","access_key":"old"}]}`))
	for _, key := range []string{"old", "replacement"} {
		store := FileStore{Settings: relayconfig.FileStore{Path: filepath.Join(t.TempDir(), "config.json")}}
		pending := pendingCredential(time.Now()).onlyInstallation()
		pending.RelayURL = address
		pending.RelayRevision = PairingRevision{Profile: encode(previous[:])}
		_, err := store.Update(t.Context(), func(s *Snapshot) error {
			s.Profiles = []relayprofile.Candidate{{PublicURL: address, AccessKey: key}}
			s.ActiveRelays = []string{address}
			s.trackInstallation(pending)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		confirmations := 0
		service := New(Dependencies{Store: store, Network: fakeNetwork(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path != "/api/enrollments/installed" || key != "old" {
				t.Fatal("unexpected request while recovering", r.URL.Path)
			}
			confirmations++
			return response(http.StatusOK, struct{}{})
		})})
		result, err := service.Run(t.Context(), Request{URL: address, Operation: AuthorizeDevice}, nil)
		if key != "old" {
			if !errors.Is(err, ErrSettingsChanged) || confirmations != 0 {
				t.Fatal("stale approval could overwrite a replacement key", err)
			}
			continue
		}
		if err != nil || confirmations != 1 || result.CredentialID != pending.Credential.ID || !result.Enabled {
			t.Fatal("unchanged profile could not resume the original claim", err)
		}
	}
}

func TestInstalledRelayMatchesReloadedPreferences(t *testing.T) {
	for _, tc := range []struct{ input, saved string }{
		{"/文件", "/文件"},
		{"/a|b^", "/a|b^"},
		{"/文件%2Fx", "/%E6%96%87%E4%BB%B6%2Fx"},
	} {
		const origin = "https://private.example"
		store := FileStore{Settings: relayconfig.FileStore{Path: filepath.Join(t.TempDir(), "config.json")}}
		service := New(Dependencies{Store: store, Network: fakeNetwork(func(*http.Request) (*http.Response, error) {
			return response(http.StatusOK, discovery{Version: 1, Access: "open", RelayURL: origin + tc.input})
		})})
		result, err := service.Run(t.Context(), Request{URL: origin + tc.input, Operation: AddProfile, AccessKey: "key"}, nil)
		if err != nil || result.RelayURL != origin+tc.saved || !result.Enabled {
			t.Fatal("unexpected committed mount", result.RelayURL, err)
		}
		saved, err := store.Load()
		if err != nil {
			t.Fatal(err)
		}
		rows := saved.Preferences("").Relays
		if len(rows) != 1 || rows[0].URL != result.RelayURL || rows[0].Enabled != result.Enabled {
			t.Fatal("setup and reloaded preferences disagree")
		}
	}
}

func TestSetupStorePreservesEnvOriginOpAndWrapsTransactionFailures(t *testing.T) {
	root := t.TempDir()
	corrupt := filepath.Join(root, "corrupt.json")
	if err := os.WriteFile(corrupt, []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(relayconfig.ConfigFileEnvironment, corrupt)
	_, err := (FileStore{}).Load()
	desc, ok := relayconfig.DescribeError(err)
	if !ok || desc.Op != relayconfig.OpLoad || desc.Origin != relayconfig.OriginEnvironment || desc.Path != corrupt || !strings.Contains(err.Error(), relayconfig.ConfigFileEnvironment) {
		t.Fatalf("setup Load(corrupt) = %v (desc=%+v ok=%v)", err, desc, ok)
	}

	parentFile := filepath.Join(root, "parent-file")
	if err := os.WriteFile(parentFile, []byte("file"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, blocked := range []string{
		filepath.Join(parentFile, "config.json"),
		filepath.Join(parentFile, "nested", "config.json"),
	} {
		t.Setenv(relayconfig.ConfigFileEnvironment, blocked)
		_, err = (FileStore{}).Load()
		desc, ok = relayconfig.DescribeError(err)
		if !ok || desc.Op != relayconfig.OpLoad || desc.Kind != relayconfig.FailureNotDirectory || desc.Origin != relayconfig.OriginEnvironment || !errors.Is(err, statefile.ErrParentNotDirectory) || !strings.Contains(err.Error(), "cannot load sharing configuration from "+relayconfig.ConfigFileEnvironment+":") {
			t.Fatalf("setup Load(%q) = %v (desc=%+v ok=%v)", blocked, err, desc, ok)
		}
		_, err = (FileStore{}).Update(t.Context(), func(*Snapshot) error { return nil })
		desc, ok = relayconfig.DescribeError(err)
		if !ok || desc.Op != relayconfig.OpSave || desc.Kind != relayconfig.FailureNotDirectory || desc.Origin != relayconfig.OriginEnvironment || !errors.Is(err, statefile.ErrParentNotDirectory) || !strings.Contains(err.Error(), "cannot save sharing configuration to "+relayconfig.ConfigFileEnvironment+":") {
			t.Fatalf("setup Update(%q) = %v (desc=%+v ok=%v)", blocked, err, desc, ok)
		}
	}

	// Lock-free Load on a non-existent path must not create parent directories
	// or leave .lock artifacts behind.
	missingDir := filepath.Join(root, "never-created-dir")
	t.Setenv(relayconfig.ConfigFileEnvironment, filepath.Join(missingDir, "config.json"))
	if _, err := (FileStore{}).Load(); err != nil {
		t.Fatalf("setup Load(missing) = %v", err)
	}
	if _, statErr := os.Stat(missingDir); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("setup Load(missing) unexpectedly created directory or lock: %v", statErr)
	}

	// Losing access to the whole directory leaves the active pairing unknown.
	// Both readers and writers must surface the underlying storage error.
	brokenSetupCfg := filepath.Join(root, "broken-setup.json")
	if err := os.WriteFile(brokenSetupCfg, []byte(`{"profiles":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	setupDir := filepath.Join(statefile.StateDirectory(brokenSetupCfg), "setup")
	if err := os.MkdirAll(filepath.Dir(setupDir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(setupDir, []byte("file"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(relayconfig.ConfigFileEnvironment, brokenSetupCfg)
	for _, invoke := range []struct {
		name string
		run  func() error
	}{
		{"Load", func() error { _, err := (FileStore{}).Load(); return err }},
		{"Update", func() error {
			_, err := (FileStore{}).Update(t.Context(), func(*Snapshot) error { return nil })
			return err
		}},
	} {
		err = invoke.run()
		desc, ok = relayconfig.DescribeError(err)
		if !ok || desc.Op != relayconfig.OpLoad || desc.Origin != relayconfig.OriginEnvironment || desc.TargetPath() != setupDir {
			t.Fatalf("setup %s(invalid setup directory) = %v (desc=%+v ok=%v)", invoke.name, err, desc, ok)
		}
	}

	t.Setenv(relayconfig.ConfigFileEnvironment, "")
	if _, err := (FileStore{}).Load(); !errors.Is(err, relayconfig.ErrEmptyConfigFileEnv) {
		t.Fatalf("setup Load(empty env) = %v, want ErrEmptyConfigFileEnv", err)
	}
}

func TestEnrollmentRejectsUnsafeUserCodes(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	for _, valid := range []string{"ABCD-EFGH", "PAIR", "1234 5678"} {
		if !validUserCode(valid) {
			t.Fatal(valid)
		}
	}
	if validUserCode(string([]byte{0xff})) {
		t.Fatal("invalid UTF-8 code accepted")
	}
	invalidCodes := []string{
		"",
		"   ",
		" ABCD",
		"ABCD ",
		"ABCD\nFAKE",
		"ABCD\rFAKE",
		"ABCD\tEFGH",
		"ABCD\x1b[31m",
		"ABCD\u009b31m",
		"ABCD\u202eEFGH",
		"ABCD\u2028EFGH",
		"ABCD\u2029EFGH",
		strings.Repeat("A", maximumUserCodeBytes+1),
	}

	for _, bad := range invalidCodes {
		store := &memoryStore{saved: prior()}
		service := New(Dependencies{
			Store: store,
			Now:   func() time.Time { return now },
			Network: fakeNetwork(func(req *http.Request) (*http.Response, error) {
				switch req.URL.Path {
				case "/.well-known/windshare":
					return response(http.StatusOK, map[string]any{
						"version": 1, "access": "restricted",
						"relay_url": "https://private.example", "console_url": "https://console.example",
					})
				case "/api/enrollments":
					return response(http.StatusOK, map[string]any{
						"enrollment_id": "enrollment", "user_code": bad,
						"verification_uri_complete": "https://console.example/?code=ok",
						"expires_at":                now.Add(time.Minute).UnixMilli(),
						"interval_ms":               5000,
					})
				default:
					t.Fatalf("unexpected request %s", req.URL)
					return nil, nil
				}
			}),
		})
		service.dependencies.Network.public = service.dependencies.Network.client
		if _, err := service.Run(t.Context(), Request{URL: "https://private.example", Operation: AddProfile, DeviceName: "CLI", ConfirmConsole: acceptConsole}, nil); err == nil || !strings.Contains(err.Error(), "invalid enrollment response") {
			t.Fatalf("enrollment accepted invalid user_code %q: err=%v", bad, err)
		}
	}
}
