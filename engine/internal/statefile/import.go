package statefile

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
)

// MarkSettingsImport binds approval invalidation to publication of Settings.
func (tx *Transaction) MarkSettingsImport() error {
	return tx.Put(SettingsImport, []byte(rand.Text()))
}

// The import token doubles as the staging file identity. Only the atomic
// settings rename consumes it, even if the incoming settings are identical.
var importToken = regexp.MustCompile("^[A-Z2-7]+$")

func (tx *Transaction) importSource(marker mutation) (string, error) {
	if marker.Delete || !importToken.Match(marker.Data) {
		return "", ErrCorruptCommit
	}
	return filepath.Join(filepath.Dir(tx.path), stagingPrefix+"import-"+string(marker.Data)), nil
}

func (tx *Transaction) commitImport(ctx context.Context, marker mutation, journal []byte) error {
	source, err := tx.importSource(marker)
	settings, ok := tx.changes[Settings]
	if err != nil || !ok || settings.Delete {
		return ErrCorruptCommit
	}
	if err := prepare(ctx, tx.path, source, settings.Data); err != nil {
		return err
	}
	// Recovery must never mistake a staging name lost in a crash for a
	// successful rename. Persist it before publishing the conditional journal.
	if err := syncDirectory(source); err != nil {
		return errors.Join(err, removeStaging(source))
	}
	path := filepath.Join(StateDirectory(tx.path), commitName)
	if err := Write(ctx, path, journal); err != nil {
		return errors.Join(err, discardImport(path, source))
	}
	if err := replaceFile(ctx, source, tx.path); err != nil {
		// A lost acknowledgement may follow a successful rename. Recovery
		// decides using the source name, without replaying the replacement.
		return errors.Join(err, tx.recover(ctx))
	}
	if err := syncDirectory(tx.path); err != nil {
		return err
	}
	return tx.recover(ctx)
}

func discardImport(journal, source string) error {
	// While the journal exists, the staging name is proof of non-publication.
	if err := Remove(journal); err != nil {
		return err
	}
	return Remove(source)
}

func (tx *Transaction) recoverImport(ctx context.Context, changes []mutation) error {
	var marker mutation
	var settings *mutation
	var sidecars []mutation
	for _, change := range changes {
		if change.Name == Settings {
			settings = &change
			continue
		}
		if change.Name == SettingsImport {
			marker = change
		}
		sidecars = append(sidecars, change)
	}
	source, err := tx.importSource(marker)
	if err != nil || settings == nil {
		return ErrCorruptCommit
	}
	journal := filepath.Join(StateDirectory(tx.path), commitName)
	if info, err := os.Lstat(source); err == nil {
		if !info.Mode().IsRegular() {
			return ErrCorruptCommit
		}
		slog.Debug("settings_import_discarded", "settings_path", tx.path)
		return discardImport(journal, source)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	// Never use the transaction's staged bytes as proof of publication.
	// A missing staging file alone cannot justify replacing unrelated state.
	published, err := (&Transaction{path: tx.path}).Read(Settings)
	if err != nil {
		return err
	}
	if !bytes.Equal(published, settings.Data) {
		return ErrCorruptCommit
	}
	if err := tx.apply(ctx, sidecars); err != nil {
		return err
	}
	slog.Debug("settings_import_committed", "settings_path", tx.path, "records", recordNames(sidecars))
	return Remove(journal)
}
