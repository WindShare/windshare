package relaysetup

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/windshare/windshare/engine/internal/statefile"
	"github.com/windshare/windshare/engine/relayconfig"
)

func TestCheckpointDoesNotRewriteSettingsAndCorruptionIsIsolated(t *testing.T) {
	settings := relayconfig.FileStore{Path: filepath.Join(t.TempDir(), "config.json")}
	initial := prior()
	if err := settings.Save(initial.Config); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(settings.Path)
	store := FileStore{Settings: settings}
	pending := expiredPending(time.Now())
	if _, err := store.Update(t.Context(), func(snapshot *Snapshot) error { snapshot.Pending = pending; return nil }); err != nil {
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
	if err := settings.Save(imported); err != nil {
		t.Fatal(err)
	}
	snapshot, err := store.Load()
	if err != nil || snapshot.Pending == nil || snapshot.Pending.OperationID != pending.OperationID ||
		snapshot.SettingsRevision() != imported.SettingsRevision() {
		t.Fatal("import lost operation or settings", snapshot, err)
	}
	if snapshot.Pending.SettingsRevision == snapshot.SettingsRevision() {
		t.Fatal("settings edits were excluded from revision")
	}
	if err := os.WriteFile(journal, []byte("broken checkpoint"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Load(); err == nil {
		t.Fatal("corrupt checkpoint accepted")
	}
	if config, err := settings.Load(); err != nil || config.SettingsRevision() != imported.SettingsRevision() {
		t.Fatal("workflow corruption blocked sharing settings", err)
	}
}

func TestCheckpointDecoderRejectsIllegalStagePayloads(t *testing.T) {
	pending := expiredPending(time.Now())
	for _, stage := range []setupPhase{
		requesting{}, requesting{RetryStarted: true}, pending.phase,
		installing{Enrollment: pending.enrollment(), Credential: credential{ID: "credential", AccessKey: "key"}},
	} {
		value := pending.withPhase(stage)
		encoded, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		var restored PendingSetup
		if err := json.Unmarshal(encoded, &restored); err != nil || !reflect.DeepEqual(restored.phase, stage) {
			t.Fatal("checkpoint did not round-trip", err)
		}
	}
	encoded, _ := json.Marshal(pending)
	var document checkpointDocument
	if err := json.Unmarshal(encoded, &document); err != nil {
		t.Fatal(err)
	}
	for _, input := range []struct{ stage, data string }{
		{"installing", `{"enrollment":{}}`},
		{"requesting", `{"credential":{"id":"credential","access_key":"key"}}`},
		{"cancelling", `{"enrollment_id":"enrollment","credential":{"id":"credential","access_key":"key"}}`},
		{"requesting", "null"},
		{"unknown", "{}"},
	} {
		document.Stage, document.Data = input.stage, json.RawMessage(input.data)
		data, _ := json.Marshal(document)
		var result PendingSetup
		if err := json.Unmarshal(data, &result); err == nil {
			t.Fatalf("accepted invalid %s checkpoint", input.stage)
		}
	}
	if _, err := relayconfig.Decode(strings.NewReader(`{"profiles":[],"pending_setup":{}}`)); err == nil {
		t.Fatal("runtime state accepted as settings")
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

	// Storage failures inside setup snapshot reads (for example, an oversized
	// pending checkpoint record) must keep OpLoad, point at the failing sidecar
	// record, and never misreport config.json as exceeding the 64 KiB limit.
	brokenSetupCfg := filepath.Join(root, "broken-setup.json")
	if err := os.WriteFile(brokenSetupCfg, []byte(`{"profiles":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	setupRecord := filepath.Join(statefile.StateDirectory(brokenSetupCfg), "setup", "oversized.json")
	if err := os.MkdirAll(filepath.Dir(setupRecord), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(setupRecord, []byte(strings.Repeat("x", 300*1024)), 0o600); err != nil {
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
		if !ok || desc.Op != relayconfig.OpLoad || desc.Kind != relayconfig.FailureStorageIO || desc.Origin != relayconfig.OriginEnvironment {
			t.Fatalf("setup %s(oversized checkpoint) = %v (desc=%+v ok=%v)", invoke.name, err, desc, ok)
		}
		if desc.TargetPath() != setupRecord || desc.UserPath() != setupRecord {
			t.Fatalf("setup %s(oversized checkpoint) blamed wrong path: target=%q user=%q want=%q", invoke.name, desc.TargetPath(), desc.UserPath(), setupRecord)
		}
		if relayconfig.IsUsageError(err) || strings.Contains(err.Error(), "64 KiB") {
			t.Fatalf("setup %s(oversized checkpoint) falsely reported config 64 KiB usage error: %q", invoke.name, err.Error())
		}
	}

	t.Setenv(relayconfig.ConfigFileEnvironment, "")
	if _, err := (FileStore{}).Load(); !errors.Is(err, relayconfig.ErrEmptyConfigFileEnv) {
		t.Fatalf("setup Load(empty env) = %v, want ErrEmptyConfigFileEnv", err)
	}
}

func TestEnrollmentAndCheckpointRejectUnsafeUserCodes(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	base := expiredPending(now)

	for _, valid := range []string{"ABCD-EFGH", "PAIR", "1234 5678"} {
		approval := base.enrollment()
		approval.UserCode = valid
		encoded, err := json.Marshal(base.withPhase(awaiting{Enrollment: approval}))
		if err != nil {
			t.Fatalf("valid user_code %q rejected on marshal: %v", valid, err)
		}
		var restored PendingSetup
		if err := json.Unmarshal(encoded, &restored); err != nil || restored.enrollment().UserCode != valid {
			t.Fatalf("valid user_code %q rejected on unmarshal: %v", valid, err)
		}
	}

	if _, err := json.Marshal(base.withPhase(awaiting{Enrollment: func() enrollment {
		approval := base.enrollment()
		approval.UserCode = string([]byte{0xff, 'A'})
		return approval
	}()})); err == nil {
		t.Fatal("checkpoint marshal accepted invalid UTF-8 user_code")
	}

	rawCheckpoint, err := json.Marshal(base)
	if err != nil {
		t.Fatal(err)
	}
	var doc checkpointDocument
	if err := json.Unmarshal(rawCheckpoint, &doc); err != nil {
		t.Fatal(err)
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
		approval := base.enrollment()
		approval.UserCode = bad
		phaseBytes, _ := json.Marshal(awaiting{Enrollment: approval})
		doc.Data = phaseBytes
		payload, _ := json.Marshal(doc)
		var restored PendingSetup
		if err := json.Unmarshal(payload, &restored); err == nil {
			t.Fatalf("checkpoint accepted invalid user_code %q", bad)
		}

		store := &memoryStore{saved: prior()}
		service := New(Dependencies{
			Store: store,
			Now:   func() time.Time { return now },
			HTTP: fakeHTTP(func(req *http.Request) (*http.Response, error) {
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
		service.dependencies.PublicHTTP = service.dependencies.HTTP
		if _, err := service.Run(t.Context(), Request{URL: "https://private.example", Operation: AddProfile, DeviceName: "CLI", ConfirmConsole: acceptConsole}, nil); err == nil || !strings.Contains(err.Error(), "invalid enrollment response") {
			t.Fatalf("enrollment accepted invalid user_code %q: err=%v", bad, err)
		}
	}
}
