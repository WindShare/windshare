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

var (
	// These qualify only the caller's own write. Failure while recovering
	// a previous writer must never imply that a new edit was committed.
	ErrSettingsPending = errors.New("settings committed with recovery pending")
	ErrSettingsUnknown = errors.New("settings commit could not be confirmed")
	stageToken         = regexp.MustCompile("^[A-Z2-7]+$")
)

// MarkSettingsImport invalidates approvals even on a byte-identical import.
// Incremental edits have their own staging identity and keep this revision.
func (tx *Transaction) MarkSettingsImport() error {
	return tx.Put(SettingsImport, []byte(rand.Text()))
}

func (m mutation) valid() bool {
	if m.Name == Settings {
		return !m.Delete && stageToken.MatchString(m.StageID)
	}
	if m.StageID != "" || m.Delete && len(m.Data) != 0 {
		return false
	}
	return m.Name != SettingsImport || !m.Delete && stageToken.Match(m.Data)
}

func publishSettings(ctx context.Context, path string, data []byte) error {
	outcome, err := Publish(ctx, path, data)
	if outcome == ReplacementUnknown || outcome == DurabilityUncertain {
		return errors.Join(ErrSettingsUnknown, err)
	}
	return err
}

func (tx *Transaction) stagingPath(settings mutation) string {
	return filepath.Join(filepath.Dir(tx.path), stagingPrefix+settings.StageID)
}

// The settings rename commits the user's decision. Until then the journal
// cannot authorize an installation, revocation or change in approval policy.
func (tx *Transaction) commitSettings(ctx context.Context, settings mutation, sidecars []mutation,
	replace func(context.Context, string, string) error,
) error {
	journal, err := encodeJournal(append(sidecars, settings))
	if err != nil {
		return err
	}
	source := tx.stagingPath(settings)
	if err := prepare(ctx, tx.path, source, settings.Data); err != nil {
		return err
	}
	// A lost staging name must not look like a successful rename after a crash.
	if err := syncDirectory(source); err != nil {
		return errors.Join(err, removeStaging(source))
	}
	path := filepath.Join(StateDirectory(tx.path), commitName)
	if err := Write(ctx, path, journal); err != nil {
		return errors.Join(err, discardSettings(path, source))
	}
	if err := ctx.Err(); err != nil {
		return errors.Join(err, discardSettings(path, source))
	}
	if err := replace(ctx, source, tx.path); err != nil {
		published, checkErr := tx.published(settings)
		if checkErr != nil {
			slog.Debug("settings_commit_unknown", "commit_id", settings.StageID, "error", err, "check_error", checkErr)
			return errors.Join(ErrSettingsUnknown, err, checkErr)
		}
		if !published {
			return errors.Join(err, discardSettings(path, source))
		}
		slog.Debug("settings_rename_confirmed", "commit_id", settings.StageID)
	}
	if err := syncDirectory(tx.path); err != nil {
		return errors.Join(ErrSettingsUnknown, err)
	}
	if err := tx.finishSettings(ctx, settings, sidecars); err != nil {
		return errors.Join(ErrSettingsPending, err)
	}
	return nil
}

func discardSettings(journal, source string) error {
	// While the journal exists, the staging name is proof of non-publication.
	if err := Remove(journal); err != nil {
		return err
	}
	return Remove(source)
}

func (tx *Transaction) published(settings mutation) (bool, error) {
	if info, err := os.Lstat(tx.stagingPath(settings)); err == nil {
		if !info.Mode().IsRegular() {
			return false, ErrCorruptCommit
		}
		return false, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	// Read from disk, never the proposed bytes in the writer's transaction.
	data, err := (&Transaction{path: tx.path}).Read(Settings)
	if errors.Is(err, os.ErrNotExist) || err == nil && !bytes.Equal(data, settings.Data) {
		return false, ErrCorruptCommit
	}
	return err == nil, err
}

func (tx *Transaction) recoverSettings(ctx context.Context, settings mutation, sidecars []mutation) error {
	published, err := tx.published(settings)
	if err != nil {
		return err
	}
	if !published {
		slog.Debug("settings_commit_discarded", "commit_id", settings.StageID)
		err := discardSettings(filepath.Join(StateDirectory(tx.path), commitName), tx.stagingPath(settings))
		if err != nil && tx.readOnly() {
			// The old snapshot is intact even when cleanup has to wait.
			slog.Debug("settings_discard_pending", "commit_id", settings.StageID, "error", err)
			return nil
		}
		return err
	}
	if err := syncDirectory(tx.path); err != nil {
		return err
	}
	return tx.finishSettings(ctx, settings, sidecars)
}

func (tx *Transaction) finishSettings(ctx context.Context, settings mutation, sidecars []mutation) error {
	write := Write
	if tx.readOnly() {
		// Sharing can read the verified journal without waiting for Windows retries.
		write = writeOnce
	}
	err := tx.apply(ctx, sidecars, write)
	if err == nil {
		err = Remove(filepath.Join(StateDirectory(tx.path), commitName))
	}
	if err == nil {
		slog.Debug("settings_committed", "commit_id", settings.StageID, "records", recordNames(sidecars))
		return nil
	}
	slog.Debug("settings_recovery_pending", "commit_id", settings.StageID, "error", err)
	if !tx.readOnly() {
		return err
	}
	// Readers hold the same lock as writers. The verified journal supplies
	// one coherent snapshot even if only some sidecars reached disk. Writers
	// must finish replay before they can publish another transaction.
	tx.recovered = map[string]mutation{Settings: settings}
	for _, edit := range sidecars {
		tx.recovered[edit.Name] = edit
	}
	return nil
}
