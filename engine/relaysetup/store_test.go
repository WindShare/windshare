package relaysetup

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/windshare/windshare/engine/internal/statefile"
	"github.com/windshare/windshare/engine/relayconfig"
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

func TestAmbiguousGrantCannotResumeOrRevoke(t *testing.T) {
	settings := relayconfig.FileStore{Path: filepath.Join(t.TempDir(), "config.json")}
	store := FileStore{Settings: settings}
	pending := pendingCredential(time.Now()).onlyInstallation()
	pending.RelayURL += "/é%2Fx"
	work := revocation{claimAuthority: pending.claimAuthority, EnrollmentID: pending.EnrollmentID, KeyDigest: relayconfig.CredentialDigest(pending.Credential.AccessKey)}
	dir := filepath.Join(settings.Path+".state", "setup")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, pending.OperationID+".json")
	for _, record := range []checkpointDocument{{Installation: pending}, {Revocation: &work}} {
		data, err := encodeRecord(record)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		current, err := store.Load()
		if err != nil || len(current.invalidRecords) != 1 || len(current.installations)+len(current.revocations) != 0 {
			t.Fatal("ambiguous receipt authorized a request or blocked settings", err)
		}
	}
	pending.RelayURL = "https://private.example/%C3%A9%2Fx"
	work.RelayURL = pending.RelayURL
	if pending.validate() != nil || !work.valid() {
		t.Fatal("explicitly bound receipts must remain usable")
	}
}

func TestOfflineKeyReceiptMatchesReloadedPreferences(t *testing.T) {
	store := FileStore{Settings: relayconfig.FileStore{Path: filepath.Join(t.TempDir(), "config.json")}}
	service := New(Dependencies{Store: store, Network: fakeNetwork(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("offline")
	})})
	request := Request{URL: "https://private.example/é%2Fx", Operation: AddProfile, AccessKey: "manual"}
	receipt, err := service.Run(t.Context(), request, nil)
	if err != nil {
		t.Fatal(err)
	}
	saved, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	rows := saved.Preferences("").Relays
	if len(rows) != 1 || rows[0].URL != "https://private.example/%C3%A9%2Fx" || !rows[0].Enabled {
		t.Fatalf("unexpected saved relays: %+v", rows)
	}
	if receipt.RelayURL != rows[0].URL || receipt.Enabled != rows[0].Enabled {
		t.Fatalf("receipt (%q, enabled=%t) disagrees with saved relay %+v", receipt.RelayURL, receipt.Enabled, rows[0])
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
