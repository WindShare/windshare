package statefile

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"sort"
)

const (
	SettingsImport       = "settings-import"
	ConsoleApprovals     = "console-approvals.json"
	CommunityEligibility = "community-eligibility.json"
	Settings             = "settings"
	maximumCommitBytes   = 256 * 1024
	commitName           = "commit.json"
)

var (
	ErrRecordTooLarge = errors.New("state record too large")
	// ErrCorruptCommit identifies an invalid or oversized pending commit log.
	ErrCorruptCommit = errors.New("invalid local commit")
)

type mutation struct {
	Name    string `json:"name"`
	Data    []byte `json:"data,omitempty"`
	Delete  bool   `json:"delete,omitempty"`
	StageID string `json:"stage_id,omitempty"`
}

// Transaction coordinates settings and operation records in one local namespace.
// Optional discovery caches do not participate in these commits.
type Transaction struct {
	path    string
	changes map[string]mutation
	// Only a read-only snapshot may use a verified journal while a sidecar is busy.
	recovered map[string]mutation
}

func StateDirectory(path string) string { return path + ".state" }

// SettingsPath lets configuration errors identify the same file held by the transaction.
func (tx *Transaction) SettingsPath() string { return tx.path }

// Read observes local state without requiring a writable directory or lock
// when no multi-file commit is awaiting recovery. A pending commit is
// resolved under the writer lock so readers never observe a partial commit.
func Read(ctx context.Context, path string, action func(*Transaction) error) error {
	if path == "" {
		return os.ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	commitPath := filepath.Join(StateDirectory(path), commitName)
	_, err := os.Stat(commitPath)
	if errors.Is(err, os.ErrNotExist) {
		return action(&Transaction{path: path})
	}
	if err != nil {
		if parentNotDirectory(path) {
			return &fs.PathError{Op: "read", Path: path, Err: ErrParentNotDirectory}
		}
		// If only the .state sidecar path is not a directory, no pending commit
		// exists; match Windows by letting lock-free Settings reads proceed.
		if parentNotDirectory(commitPath) {
			return action(&Transaction{path: path})
		}
		// Attribute shared-ancestor or path-level stat failures (such as an
		// inaccessible parent directory, symlink loop, or invalid path) to path
		// rather than exposing the internal commit log path.
		if _, pathErr := os.Stat(path); pathErr != nil && !errors.Is(pathErr, os.ErrNotExist) {
			return pathErr
		}
		return err
	}
	return WithLock(ctx, path, func() error {
		tx := &Transaction{path: path}
		if err := tx.recover(ctx); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		return action(tx)
	})
}

// InspectSettings never replays a pending transaction. A diagnostic must fail
// closed instead of writing state or probing a partially committed relay list.
func InspectSettings(path string) ([]byte, error) {
	_, err := os.Stat(filepath.Join(StateDirectory(path), commitName))
	if err == nil {
		return nil, errors.New("settings transaction pending")
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	return (&Transaction{path: path}).Read(Settings)
}

// ReadSettings needs no writable directory in the ordinary sharing path. A
// pending multi-file commit is recovered first; otherwise atomic replacement
// guarantees that a concurrent writer exposes either complete settings version.
func ReadSettings(ctx context.Context, path string) ([]byte, error) {
	var result []byte
	err := Read(ctx, path, func(tx *Transaction) error {
		var err error
		result, err = tx.Read(Settings)
		return err
	})
	return result, err
}

func Transact(ctx context.Context, path string, action func(*Transaction) error) error {
	return WithLock(ctx, path, func() error {
		tx := &Transaction{path: path, changes: make(map[string]mutation)}
		if err := tx.recover(ctx); err != nil {
			return err
		}
		if err := action(tx); err != nil {
			return err
		}
		return tx.commit(ctx)
	})
}

func (tx *Transaction) location(name string) (string, error) {
	if name == Settings {
		return tx.path, nil
	}
	// Records cannot escape the settings namespace or replace the recovery log.
	if name != SettingsImport && name != CommunityEligibility && name != ConsoleApprovals && (!filepath.IsLocal(name) || filepath.Dir(filepath.FromSlash(name)) != "setup" || filepath.Ext(name) != ".json") {
		return "", errors.New("invalid operation record name")
	}
	return filepath.Join(StateDirectory(tx.path), filepath.FromSlash(name)), nil
}

func (tx *Transaction) Read(name string) ([]byte, error) {
	edits := tx.changes
	if edits == nil {
		edits = tx.recovered
	}
	if edit, ok := edits[name]; ok {
		if edit.Delete {
			return nil, os.ErrNotExist
		}
		return bytes.Clone(edit.Data), nil
	}
	path, err := tx.location(name)
	if err != nil {
		return nil, err
	}
	file, err := OpenRegular(path)
	if err != nil {
		if !errors.Is(err, ErrNotRegularFile) && parentNotDirectory(path) {
			return nil, &fs.PathError{Op: "read", Path: path, Err: ErrParentNotDirectory}
		}
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maximumCommitBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maximumCommitBytes {
		return nil, &fs.PathError{Op: "read", Path: path, Err: ErrRecordTooLarge}
	}
	return data, nil
}

func (tx *Transaction) Operations() ([]string, error) {
	names, err := tx.storedOperations()
	if err != nil || len(tx.recovered) == 0 {
		return names, err
	}
	// A journal can add or delete receipts as well as replace them.
	result := names[:0]
	for _, name := range names {
		if _, replaced := tx.recovered[name]; !replaced {
			result = append(result, name)
		}
	}
	for name, change := range tx.recovered {
		if !change.Delete && filepath.Dir(name) == "setup" {
			result = append(result, name)
		}
	}
	sort.Strings(result)
	return result, nil
}

func (tx *Transaction) storedOperations() ([]string, error) {
	setupDir := filepath.Join(StateDirectory(tx.path), "setup")
	entries, err := os.ReadDir(setupDir)
	if errors.Is(err, os.ErrNotExist) {
		// On Windows ReadDir also reports PATH_NOT_FOUND for an existing
		// regular file. Only a missing directory means there are no records.
		if runtime.GOOS == "windows" {
			if info, statErr := os.Stat(setupDir); statErr == nil && !info.IsDir() {
				return nil, &fs.PathError{Op: "readdir", Path: setupDir, Err: ErrParentNotDirectory}
			} else if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
				return nil, statErr
			}
		}
		return nil, nil
	}
	if err != nil {
		// Match Windows when an ancestor (.state) is not a directory: no
		// pending setup records exist, while writes still report ErrParentNotDirectory.
		if parentNotDirectory(setupDir) {
			return nil, nil
		}
		return nil, err
	}
	var names []string
	for _, entry := range entries {
		if !entry.IsDir() && filepath.Ext(entry.Name()) == ".json" {
			names = append(names, "setup/"+entry.Name())
		}
	}
	return names, nil
}

func (tx *Transaction) readOnly() bool { return tx.changes == nil }

func (tx *Transaction) Put(name string, data []byte) error {
	if tx.readOnly() {
		return errors.New("state transaction is read-only")
	}
	if _, err := tx.location(name); err != nil {
		return err
	}
	tx.changes[name] = mutation{Name: name, Data: bytes.Clone(data)}
	return nil
}

func (tx *Transaction) Delete(name string) error {
	if tx.readOnly() {
		return errors.New("state transaction is read-only")
	}
	if name == Settings {
		return errors.New("settings cannot be deleted by an operation")
	}
	if _, err := tx.location(name); err != nil {
		return err
	}
	tx.changes[name] = mutation{Name: name, Delete: true}
	return nil
}

func (tx *Transaction) apply(ctx context.Context, changes []mutation, write func(context.Context, string, []byte) error) error {
	for _, edit := range changes {
		path, err := tx.location(edit.Name)
		if err != nil {
			return err
		}
		if edit.Delete {
			err = Remove(path)
		} else {
			err = write(ctx, path, edit.Data)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (tx *Transaction) commit(ctx context.Context) error {
	if len(tx.changes) == 0 {
		return nil
	}
	settings, publishing := tx.changes[Settings]
	if marker, importing := tx.changes[SettingsImport]; importing && (!publishing || !marker.valid()) {
		return ErrCorruptCommit
	}
	if publishing && len(tx.changes) == 1 {
		return publishSettings(ctx, tx.path, settings.Data)
	}
	changes := make([]mutation, 0, len(tx.changes))
	for _, change := range tx.changes {
		if change.Name != Settings {
			changes = append(changes, change)
		}
	}
	sort.Slice(changes, func(i, j int) bool { return changes[i].Name < changes[j].Name })
	if publishing {
		settings.StageID = rand.Text()
		return tx.commitSettings(ctx, settings, changes, replaceFile)
	}
	if len(changes) == 1 {
		return tx.apply(ctx, changes, Write)
	}
	data, err := encodeJournal(changes)
	if err != nil {
		return err
	}
	// Without a settings rename, the journal itself commits the records.
	if err := Write(ctx, filepath.Join(StateDirectory(tx.path), commitName), data); err != nil {
		return err
	}
	slog.Debug("local_state_commit", "settings_path", tx.path, "records", recordNames(changes))
	return tx.recover(ctx)
}

func encodeJournal(changes []mutation) ([]byte, error) {
	data, err := json.Marshal(changes)
	if len(data) > maximumCommitBytes {
		return nil, errors.New("local commit is too large")
	}
	return data, err
}

func (tx *Transaction) recover(ctx context.Context) error {
	return tx.recoverWith(ctx, OpenRegular)
}

func (tx *Transaction) recoverWith(ctx context.Context, open func(string) (*os.File, error)) error {
	path := filepath.Join(StateDirectory(tx.path), commitName)
	file, err := open(path)
	if errors.Is(err, os.ErrNotExist) || isNotDirError(err) {
		// When only the .state sidecar path is a non-directory on Unix, no
		// pending commit exists; match Windows so sidecar accesses report
		// ErrParentNotDirectory on the path they actually touch.
		return nil
	}
	if errors.Is(err, ErrNotRegularFile) {
		slog.Debug("local_state_recovery_rejected", "settings_path", tx.path, "commit_path", path, "reason", "not_regular_file")
		return &fs.PathError{Op: "read", Path: path, Err: ErrCorruptCommit}
	}
	if err != nil {
		return err
	}
	data, err := io.ReadAll(io.LimitReader(file, maximumCommitBytes+1))
	_ = file.Close()
	if err != nil {
		return err
	}
	if len(data) > maximumCommitBytes {
		return &fs.PathError{Op: "read", Path: path, Err: fmt.Errorf("%w: size exceeds limit", ErrCorruptCommit)}
	}
	var changes []mutation
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&changes); err != nil {
		return &fs.PathError{Op: "read", Path: path, Err: fmt.Errorf("%w: %w", ErrCorruptCommit, err)}
	}
	var trailing any
	if decoder.Decode(&trailing) != io.EOF || len(changes) < 2 {
		return &fs.PathError{Op: "read", Path: path, Err: ErrCorruptCommit}
	}
	seen := make(map[string]bool)
	var settings mutation
	sidecars := changes[:0]
	for _, change := range changes {
		if _, err := tx.location(change.Name); err != nil {
			return &fs.PathError{Op: "read", Path: path, Err: fmt.Errorf("%w: %w", ErrCorruptCommit, err)}
		}
		if seen[change.Name] || !change.valid() {
			return &fs.PathError{Op: "read", Path: path, Err: fmt.Errorf("%w: invalid mutation", ErrCorruptCommit)}
		}
		seen[change.Name] = true
		if change.Name == Settings {
			settings = change
		} else {
			sidecars = append(sidecars, change)
		}
	}
	if seen[Settings] {
		return tx.recoverSettings(ctx, settings, sidecars)
	}
	if seen[SettingsImport] {
		return ErrCorruptCommit
	}
	if err := tx.apply(ctx, changes, Write); err != nil {
		return fmt.Errorf("local commit awaiting recovery: %w", err)
	}
	if err := Remove(path); err != nil {
		return fmt.Errorf("local commit awaiting cleanup: %w", err)
	}
	slog.Debug("local_state_committed", "settings_path", tx.path, "records", recordNames(changes))
	return nil
}

func recordNames(changes []mutation) []string {
	names := make([]string, 0, len(changes))
	for _, change := range changes {
		names = append(names, change.Name)
	}
	return names
}
