package relayconfig

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"github.com/windshare/windshare/engine/internal/statefile"
)

func (config Config) SettingsRevision() string {
	// Revision equality must cover every persisted setting. Runtime relay values
	// omit access keys from JSON, which would hide credential-only replacements.
	data, _ := json.Marshal(config.document())
	digest := sha256.Sum256(data)
	return base64.RawURLEncoding.EncodeToString(digest[:])
}

// RelayRevision fences the profile being changed, including its key. Selection,
// capacity and all other profiles are read afresh in the committing transaction.
func (config Config) RelayRevision(address string) string {
	var target Config
	if index := config.profileIndex(address); index >= 0 {
		target.Profiles = config.Profiles[index : index+1]
	}
	return target.SettingsRevision()
}

// Read observes settings and sidecar state without acquiring a write lock or
// creating directories/lock files unless a pending multi-file commit awaits
// recovery, in which case statefile.Read escalates to a locked transaction.
func (store FileStore) Read(ctx context.Context, action func(*statefile.Transaction, Config) error) error {
	path, origin, err := store.locationWithOrigin()
	if err != nil {
		return err
	}
	var inCallback bool
	err = statefile.Read(ctx, path, func(tx *statefile.Transaction) error {
		current, err := readSettings(tx, origin)
		if err != nil {
			inCallback = true
			return err
		}
		if err := action(tx, current); err != nil {
			inCallback = true
			return err
		}
		return nil
	})
	return wrapTransactionError(path, origin, OpLoad, err, inCallback)
}

// Transact serializes read-modify-write state operations under the store's lock,
// preserving configuration path origin and wrapping commit/lock failures as save
// errors while keeping read-phase failures typed as load errors.
func (store FileStore) Transact(ctx context.Context, action func(*statefile.Transaction, Config) error) error {
	path, origin, err := store.locationWithOrigin()
	if err != nil {
		return err
	}
	var inCallback bool
	err = statefile.Transact(ctx, path, func(tx *statefile.Transaction) error {
		current, err := readSettings(tx, origin)
		if err != nil {
			inCallback = true
			return err
		}
		if err := action(tx, current); err != nil {
			inCallback = true
			return err
		}
		return nil
	})
	return wrapTransactionError(path, origin, OpSave, err, inCallback)
}

// Update serializes user edits across processes. Network activity never runs in
// its callback; setup commits use the same storage transaction boundary.
func (store FileStore) Update(ctx context.Context, change func(*Config) error) (Config, error) {
	var committed Config
	err := store.Transact(ctx, func(tx *statefile.Transaction, current Config) error {
		if err := change(&current); err != nil {
			return err
		}
		data, err := encode(current)
		if err != nil {
			return err
		}
		if err := stageConfiguration(tx, current, data); err != nil {
			return err
		}
		committed = current
		return nil
	})
	return committed, err
}

func (store FileStore) replaceEncoded(config Config, data []byte) error {
	path, origin, err := store.locationWithOrigin()
	if err != nil {
		return err
	}
	err = statefile.Transact(context.Background(), path, func(tx *statefile.Transaction) error {
		if err := stageConfiguration(tx, config, data); err != nil {
			return err
		}
		// Invalidate even in-memory approvals under the same lock. The marker
		// must precede publication, but a failed import can safely invalidate
		// approval too. Keep single-file replacements out of the recovery log
		// so a failed rename cannot replay an unwanted import on the next read.
		marker := filepath.Join(statefile.StateDirectory(path), statefile.SettingsImport)
		return statefile.Write(context.Background(), marker, []byte(rand.Text()))
	})
	return wrapTransactionError(path, origin, OpSave, err, false)
}

// StageSettings lets setup commit settings alongside its own approvals and
// eligibility changes. Every settings writer must respect in-flight revocation.
func StageSettings(tx *statefile.Transaction, config Config) error {
	data, err := encode(config)
	if err != nil {
		return err
	}
	return stageEncodedSettings(tx, config, data)
}

func stageEncodedSettings(tx *statefile.Transaction, config Config, data []byte) error {
	if err := checkRevocations(tx, config); err != nil {
		return err
	}
	return tx.Put(statefile.Settings, data)
}

func stageConfiguration(tx *statefile.Transaction, config Config, data []byte) error {
	// Pruning compares the old and new mounts. A staged write would mask
	// a profile removed outside the store and revive its previous consent.
	if err := pruneConsoleApprovals(tx, config); err != nil {
		return err
	}
	if err := stageEncodedSettings(tx, config, data); err != nil {
		return err
	}
	_, err := ReconcileEligibility(tx, config, nil)
	return err
}

// ReadSettings lets external transaction owners observe settings under the
// shared commit lock when the path was already supplied explicitly.
func ReadSettings(tx *statefile.Transaction) (Config, error) {
	return readSettings(tx, OriginExplicit)
}

func readSettings(tx *statefile.Transaction, origin PathOrigin) (Config, error) {
	data, err := tx.Read(statefile.Settings)
	if errors.Is(err, os.ErrNotExist) {
		return emptyConfig(), nil
	}
	if err != nil {
		return Config{}, wrapConfigError(tx.SettingsPath(), origin, OpLoad, mapReadError(err))
	}
	return decodeSaved(tx.SettingsPath(), origin, data)
}
