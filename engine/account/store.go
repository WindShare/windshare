package account

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"sync"

	"github.com/windshare/windshare/engine/internal/statefile"
)

var (
	// ErrInvalidState reports a corrupt, oversized, or mismatched local account
	// file that requires manual repair instead of retrying automatically.
	ErrInvalidState = errors.New("invalid account state")
	// ErrUnreadableState reports a local account file that cannot be read due
	// to filesystem permissions or an unexpected file type.
	ErrUnreadableState = errors.New("account state unreadable")
	errWriteDenied     = errors.New("account state update denied")
	errIssuerMismatch  = fmt.Errorf("%w: account store belongs to another issuer", ErrInvalidState)
)

func isLocalStoreError(err error) bool {
	return errors.Is(err, ErrInvalidState) || errors.Is(err, ErrUnreadableState) || errors.Is(err, errWriteDenied)
}

type FileStore struct{ Path string }

// Load reads the latest committed record without taking the write lock.
// statefile.Publish replaces files atomically, so concurrent readers always see a
// complete state file and never contend on an exclusive lock during polling.
func (store FileStore) Load(ctx context.Context) (Record, error) {
	if err := ctx.Err(); err != nil {
		return Record{}, err
	}
	if store.Path == "" {
		return Record{}, fmt.Errorf("%w: account storage path is empty", ErrInvalidState)
	}
	data, err := readRecord(store.Path)
	if errors.Is(err, os.ErrNotExist) {
		return Record{}, nil
	}
	if err != nil {
		return Record{}, storeFailure(errReadState, err)
	}
	var record Record
	if json.Unmarshal(data, &record) != nil {
		return Record{}, &os.PathError{Op: "decode", Path: store.Path, Err: ErrInvalidState}
	}
	return record, nil
}

func (store FileStore) Update(ctx context.Context, apply func(Record) (Record, error)) (Record, error) {
	return store.update(ctx, apply, store.Load, statefile.Publish)
}

type publishRecord func(context.Context, string, []byte) (statefile.Publication, error)

func (store FileStore) update(ctx context.Context, apply func(Record) (Record, error),
	load func(context.Context) (Record, error), publish publishRecord,
) (Record, error) {
	var result Record
	if store.Path == "" {
		return result, fmt.Errorf("%w: account storage path is empty", ErrInvalidState)
	}
	// Only a deadline before entry means lock contention. Once inside, a
	// deadline belongs to the read or commit and must preserve that context.
	var entered bool
	err := statefile.WithLock(ctx, store.Path, func() error {
		entered = true
		previous, err := load(ctx)
		if err != nil {
			return err
		}
		result, err = apply(cloneRecord(previous))
		if err != nil {
			return err
		}
		if reflect.DeepEqual(previous, result) {
			return nil
		}
		data, err := json.Marshal(result)
		if err != nil {
			return err
		}
		publication, err := publish(ctx, store.Path, data)
		if err == nil {
			return nil
		}
		// The failed readback below may erase result. Keep only the intended
		// identity so a later trusted read can resolve this specific write.
		failure := &accountWriteError{target: store.Path, cause: err, publication: publication, proposed: result.selectionKey()}
		switch publication {
		case statefile.ReplacementUnknown:
			// Keep the writer lock through the check. Another CLI can legitimately
			// change the selection immediately after unlock. Never undo that edit.
			current, readErr := load(ctx)
			failure.check = compareReplacement(previous, result, current, readErr)
			if readErr != nil {
				failure.cause = errors.Join(err, readErr)
			}
			result = current
		case statefile.NotReplaced:
			result = previous
		}
		return failure
	})
	if !entered && errors.Is(err, context.DeadlineExceeded) {
		return result, fmt.Errorf("%w: %w", errLockTimeout, err)
	}
	if errors.Is(err, os.ErrPermission) && !isLocalStoreError(err) && !writeApplied(err) {
		return result, fmt.Errorf("%w: %w", errWriteDenied, err)
	}
	return result, err
}

func compareReplacement(previous, proposed, current Record, err error) replacementCheck {
	switch {
	case err != nil:
		return checkUnreadable
	case reflect.DeepEqual(current, proposed):
		return checkProposed
	case reflect.DeepEqual(current, previous):
		return checkPrevious
	default:
		return checkDifferent
	}
}

func readRecord(path string) ([]byte, error) {
	file, err := statefile.OpenRegular(path)
	if err != nil {
		if errors.Is(err, statefile.ErrNotRegularFile) || errors.Is(err, os.ErrPermission) {
			return nil, fmt.Errorf("%w: %w", ErrUnreadableState, err)
		}
		return nil, err
	}
	defer file.Close()
	const maximumRecordBytes = 16 << 10
	data, err := io.ReadAll(io.LimitReader(file, maximumRecordBytes+1))
	if err != nil {
		if errors.Is(err, os.ErrPermission) {
			return nil, fmt.Errorf("%w: %w", ErrUnreadableState, err)
		}
		return nil, err
	}
	if len(data) > maximumRecordBytes {
		return nil, &os.PathError{Op: "read", Path: path, Err: fmt.Errorf("%w: account state too large", ErrInvalidState)}
	}
	return data, nil
}

type MemoryStore struct {
	mu     sync.Mutex
	record Record
}

// UnavailableStore rejects every persistence operation with Err so callers
// with an invalid configuration path (such as an empty WINDSHARE_CONFIG_FILE)
// surface a storage error instead of silently falling back to MemoryStore.
type UnavailableStore struct{ Err error }

func (store UnavailableStore) failure() error {
	if store.Err == nil {
		return ErrInvalidState
	}
	if isLocalStoreError(store.Err) {
		return store.Err
	}
	return fmt.Errorf("%w: %w", ErrInvalidState, store.Err)
}

func (store UnavailableStore) Load(ctx context.Context) (Record, error) {
	if err := ctx.Err(); err != nil {
		return Record{}, err
	}
	return Record{}, store.failure()
}

func (store UnavailableStore) Update(ctx context.Context, _ func(Record) (Record, error)) (Record, error) {
	if err := ctx.Err(); err != nil {
		return Record{}, err
	}
	return Record{}, store.failure()
}

func (store *MemoryStore) Load(ctx context.Context) (Record, error) {
	if err := ctx.Err(); err != nil {
		return Record{}, err
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	return cloneRecord(store.record), nil
}

func (store *MemoryStore) Update(ctx context.Context, apply func(Record) (Record, error)) (Record, error) {
	if err := ctx.Err(); err != nil {
		return Record{}, err
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	next, err := apply(cloneRecord(store.record))
	if err != nil {
		return Record{}, err
	}
	store.record = cloneRecord(next)
	return cloneRecord(next), nil
}
func cloneRecord(value Record) Record {
	if value.Credential != nil {
		credential := *value.Credential
		value.Credential = &credential
	}
	if value.Registration != nil {
		step := *value.Registration
		value.Registration = &step
	}
	return value
}
