package relayconfig

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"

	"github.com/windshare/windshare/engine/internal/statefile"
)

func (config Config) SettingsRevision() string {
	// Revision equality must cover every persisted setting. Runtime relay values
	// omit access keys from JSON, which would hide credential-only replacements.
	data, _ := json.Marshal(config.document())
	digest := sha256.Sum256(data)
	return base64.RawURLEncoding.EncodeToString(digest[:])
}

// Transact serializes read-modify-write state operations under the store's lock,
// preserving configuration path origin and wrapping storage errors as save
// failures while leaving settings decode failures typed as load errors.
func (store FileStore) Transact(ctx context.Context, action func(*statefile.Transaction, Config) error) error {
	return store.transact(ctx, OpSave, action)
}

// TransactRead serializes a read-only state observation under the store's lock
// (recovering any pending multi-file commit) so outer lock/recovery failures
// retain load semantics instead of reporting a save error.
func (store FileStore) TransactRead(ctx context.Context, action func(*statefile.Transaction, Config) error) error {
	return store.transact(ctx, OpLoad, action)
}

func (store FileStore) transact(ctx context.Context, op AccessOp, action func(*statefile.Transaction, Config) error) error {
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
	return wrapTransactionError(path, origin, op, err, inCallback)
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
		if err := tx.Put(statefile.Settings, data); err != nil {
			return err
		}
		if _, err := ReconcileEligibility(tx, current, nil); err != nil {
			return err
		}
		committed = current
		return nil
	})
	return committed, err
}

func (store FileStore) save(config Config) error {
	path, origin, err := store.locationWithOrigin()
	if err != nil {
		return err
	}
	data, err := encode(config)
	if err != nil {
		return err
	}
	err = statefile.Transact(context.Background(), path, func(tx *statefile.Transaction) error {
		if err := tx.Put(statefile.Settings, data); err != nil {
			return err
		}
		_, err := ReconcileEligibility(tx, config, nil)
		return err
	})
	return wrapTransactionError(path, origin, OpSave, err, false)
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
