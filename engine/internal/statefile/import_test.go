package statefile

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestImportRecoveryFollowsRenameEvenForIdenticalSettings(t *testing.T) {
	for _, published := range []bool{false, true} {
		path := filepath.Join(t.TempDir(), "config.json")
		tx := &Transaction{path: path}
		marker := mutation{Name: SettingsImport, Data: []byte(rand.Text())}
		changes := []mutation{{Name: Settings, Data: []byte("same")}, marker, {Name: ConsoleApprovals, Delete: true}}
		source, err := tx.importSource(marker)
		if err != nil {
			t.Fatal(err)
		}
		journal, err := json.Marshal(changes)
		if err != nil {
			t.Fatal(err)
		}
		dir := StateDirectory(path)
		for name, data := range map[string][]byte{
			path:                                 changes[0].Data,
			filepath.Join(dir, SettingsImport):   []byte("prior"),
			filepath.Join(dir, ConsoleApprovals): []byte("approved"),
			source:                               changes[0].Data,
			filepath.Join(dir, commitName):       journal,
		} {
			if err := Write(t.Context(), name, data); err != nil {
				t.Fatal(err)
			}
		}
		wantID := "prior"
		if published {
			if err := replaceFile(t.Context(), source, path); err != nil {
				t.Fatal(err)
			}
			wantID = string(marker.Data)
		}
		if _, err := ReadSettings(t.Context(), path); err != nil {
			t.Fatal(err)
		}
		if id, err := tx.Read(SettingsImport); err != nil || string(id) != wantID {
			t.Fatalf("published=%t, id=%s err=%v", published, id, err)
		}
		if _, err := tx.Read(ConsoleApprovals); errors.Is(err, os.ErrNotExist) != published {
			t.Fatalf("published=%t, approvals error=%v", published, err)
		}
		for _, file := range []string{source, filepath.Join(dir, commitName)} {
			if _, err := os.Stat(file); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("staged file left after recovery: %v", err)
			}
		}
	}
}

func TestImportRecoveryCannotApplyUnrelatedSidecars(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	tx := &Transaction{path: path}
	if err := Write(t.Context(), path, []byte("original")); err != nil {
		t.Fatal(err)
	}
	changes := []mutation{{Name: Settings, Data: []byte("replacement")}, {Name: SettingsImport, Data: []byte(rand.Text())}}
	if err := tx.recoverImport(t.Context(), changes); !errors.Is(err, ErrCorruptCommit) {
		t.Fatal("accepted a missing stage with unrelated settings", err)
	}
	if _, err := tx.Read(SettingsImport); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("published an invalid marker", err)
	}
}

func TestImportMarkerRequiresASettingsReplacement(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	err := Transact(t.Context(), path, func(tx *Transaction) error { return tx.MarkSettingsImport() })
	if !errors.Is(err, ErrCorruptCommit) {
		t.Fatal("published a marker without importing settings", err)
	}
	if _, err := os.Stat(filepath.Join(StateDirectory(path), SettingsImport)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
}
