package relaysetup

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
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
		requesting{}, pending.phase, installing{Enrollment: pending.enrollment(), Credential: credential{ID: "credential", AccessKey: "key"}},
		cancelling{EnrollmentID: pending.enrollment().ID},
	} {
		value := pending.withPhase(stage)
		encoded, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		var restored PendingSetup
		if err := json.Unmarshal(encoded, &restored); err != nil || restored.phase.stage() != stage.stage() {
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
	blocked := filepath.Join(parentFile, "config.json")
	t.Setenv(relayconfig.ConfigFileEnvironment, blocked)
	_, err = (FileStore{}).Load()
	desc, ok = relayconfig.DescribeError(err)
	if !ok || desc.Op != relayconfig.OpLoad || desc.Origin != relayconfig.OriginEnvironment || !errors.Is(err, statefile.ErrParentNotDirectory) || !strings.Contains(err.Error(), "cannot load sharing configuration from "+relayconfig.ConfigFileEnvironment+":") {
		t.Fatalf("setup Load(parent-file) = %v (desc=%+v ok=%v)", err, desc, ok)
	}
	_, err = (FileStore{}).Update(t.Context(), func(*Snapshot) error { return nil })
	desc, ok = relayconfig.DescribeError(err)
	if !ok || desc.Op != relayconfig.OpSave || desc.Origin != relayconfig.OriginEnvironment || !errors.Is(err, statefile.ErrParentNotDirectory) || !strings.Contains(err.Error(), "cannot save sharing configuration to "+relayconfig.ConfigFileEnvironment+":") {
		t.Fatalf("setup Update(parent-file) = %v (desc=%+v ok=%v)", err, desc, ok)
	}

	// Storage failures inside setup snapshot reads (for example, an oversized
	// pending checkpoint record) must still wrap as ConfigError with env origin preserved.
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
	_, err = (FileStore{}).Load()
	desc, ok = relayconfig.DescribeError(err)
	if !ok || desc.Op != relayconfig.OpLoad || desc.Origin != relayconfig.OriginEnvironment {
		t.Fatalf("setup Load(oversized checkpoint) = %v (desc=%+v ok=%v)", err, desc, ok)
	}

	t.Setenv(relayconfig.ConfigFileEnvironment, "")
	if _, err := (FileStore{}).Load(); !errors.Is(err, relayconfig.ErrEmptyConfigFileEnv) {
		t.Fatalf("setup Load(empty env) = %v, want ErrEmptyConfigFileEnv", err)
	}
}
