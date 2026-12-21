package statefile

import (
	"context"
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
		settings := mutation{Name: Settings, Data: []byte("same"), StageID: rand.Text()}
		changes := []mutation{marker, {Name: ConsoleApprovals, Delete: true}, settings}
		source := tx.stagingPath(settings)
		journal, err := json.Marshal(changes)
		if err != nil {
			t.Fatal(err)
		}
		dir := StateDirectory(path)
		for name, data := range map[string][]byte{
			path:                                 settings.Data,
			filepath.Join(dir, SettingsImport):   []byte("prior"),
			filepath.Join(dir, ConsoleApprovals): []byte("approved"),
			source:                               settings.Data,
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
	settings := mutation{Name: Settings, Data: []byte("replacement"), StageID: rand.Text()}
	sidecars := []mutation{{Name: SettingsImport, Data: []byte(rand.Text())}}
	if err := tx.recoverSettings(t.Context(), settings, sidecars); !errors.Is(err, ErrCorruptCommit) {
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

func TestSettingsRenameAcknowledgement(t *testing.T) {
	for _, tc := range []struct {
		name string
		move func(context.Context, string, string) error
		want error
	}{
		{"confirmed after lost acknowledgement", replaceFile, nil},
		{"cannot confirm publication", func(_ context.Context, source, _ string) error { return os.Remove(source) }, ErrSettingsUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.json")
			if err := Write(t.Context(), path, []byte("old")); err != nil {
				t.Fatal(err)
			}
			tx := &Transaction{path: path, changes: make(map[string]mutation)}
			settings := mutation{Name: Settings, Data: []byte("new"), StageID: rand.Text()}
			marker := mutation{Name: SettingsImport, Data: []byte(rand.Text())}
			lost := errors.New("lost rename acknowledgement")
			err := tx.commitSettings(t.Context(), settings, []mutation{marker}, func(ctx context.Context, from, to string) error {
				if err := tc.move(ctx, from, to); err != nil {
					t.Fatal(err)
				}
				return lost
			})
			if !errors.Is(err, tc.want) {
				t.Fatalf("unexpected publication result: %v", err)
			}
			id, readErr := tx.Read(SettingsImport)
			if tc.want == nil {
				if readErr != nil || string(id) != string(marker.Data) {
					t.Fatal("missing approval revision", readErr)
				}
			} else {
				if !errors.Is(err, lost) || !errors.Is(readErr, os.ErrNotExist) {
					t.Fatal("unconfirmed import invalidated approval", err, readErr)
				}
				if _, err := ReadSettings(t.Context(), path); !errors.Is(err, ErrCorruptCommit) {
					t.Fatalf("unrelated settings were trusted or overwritten: %v", err)
				}
			}
		})
	}
}

func TestCommittedViewWhileRecoveryIsBlocked(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	dir := StateDirectory(path)
	const oldRecord, newRecord = "setup/old.json", "setup/new.json"
	if err := Write(t.Context(), filepath.Join(dir, oldRecord), []byte("claimed")); err != nil {
		t.Fatal(err)
	}
	// The first sidecar blocks both later receipts. Readers still need to
	// see the removal and addition together with the committed settings.
	barrier := filepath.Join(dir, ConsoleApprovals)
	if err := os.Mkdir(barrier, privateDirectoryMode); err != nil {
		t.Fatal(err)
	}
	err := Transact(t.Context(), path, func(tx *Transaction) error {
		if err := tx.Put(Settings, []byte("active")); err != nil {
			return err
		}
		if err := tx.Put(ConsoleApprovals, []byte("approved")); err != nil {
			return err
		}
		if err := tx.Delete(oldRecord); err != nil {
			return err
		}
		return tx.Put(newRecord, []byte("revoking"))
	})
	if !errors.Is(err, ErrSettingsPending) {
		t.Fatal(err)
	}
	if err := Transact(t.Context(), path, func(*Transaction) error {
		t.Fatal("second writer overtook recovery")
		return nil
	}); err == nil || errors.Is(err, ErrSettingsPending) || errors.Is(err, ErrSettingsUnknown) {
		t.Fatal("old journal attributed to new writer", err)
	}
	check := func(tx *Transaction) error {
		names, err := tx.Operations()
		if err != nil || len(names) != 1 || names[0] != newRecord {
			t.Fatal("wrong receipt inventory", names, err)
		}
		if _, err := tx.Read(oldRecord); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("retired installation visible", err)
		}
		for name, want := range map[string]string{Settings: "active", ConsoleApprovals: "approved", newRecord: "revoking"} {
			if got, err := tx.Read(name); err != nil || string(got) != want {
				t.Fatal("mixed revisions", name, err)
			}
		}
		if err := tx.Put(Settings, []byte("oops")); err == nil {
			t.Fatal("mutable recovery snapshot")
		}
		return nil
	}
	if err := Read(t.Context(), path, check); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(barrier); err != nil {
		t.Fatal(err)
	}
	if err := Read(t.Context(), path, check); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, commitName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("journal remains", err)
	}
}
