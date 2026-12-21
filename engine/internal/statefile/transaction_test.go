package statefile

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRecoveryRespectsSettingsRenameBeforeNextImport(t *testing.T) {
	for _, applied := range []int{0, 1, 2} {
		t.Run(string(rune('0'+applied)), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.json")
			record := "setup/operation.json"
			tx := &Transaction{path: path}
			if err := Write(t.Context(), path, []byte("before")); err != nil {
				t.Fatal(err)
			}
			journal, _ := tx.location(record)
			if err := Write(t.Context(), journal, []byte("installing")); err != nil {
				t.Fatal(err)
			}
			settings := mutation{Name: Settings, Data: []byte("installed"), StageID: rand.Text()}
			changes := []mutation{{Name: record, Delete: true}, settings}
			if err := Write(t.Context(), tx.stagingPath(settings), settings.Data); err != nil {
				t.Fatal(err)
			}
			data, _ := json.Marshal(changes)
			if err := Write(t.Context(), filepath.Join(StateDirectory(path), commitName), data); err != nil {
				t.Fatal(err)
			}
			want := "before"
			if applied >= 1 {
				if err := replaceFile(t.Context(), tx.stagingPath(settings), path); err != nil {
					t.Fatal(err)
				}
				want = "installed"
			}
			if applied == 2 {
				if err := Remove(journal); err != nil {
					t.Fatal(err)
				}
			}
			// Each prefix models a process exit after a durable commit step.
			recovered, err := ReadSettings(t.Context(), path)
			if err != nil || string(recovered) != want {
				t.Fatal("settings load did not recover", err)
			}
			err = Transact(t.Context(), path, func(current *Transaction) error {
				data, err := current.Read(Settings)
				if err != nil || string(data) != want {
					t.Fatal("reader observed partial installation", string(data), err)
				}
				names, err := current.Operations()
				wantRecords := 0
				if applied == 0 {
					wantRecords = 1
				}
				if err != nil || len(names) != wantRecords {
					t.Fatal("installation record does not match commit point", names, err)
				}
				return current.Put(Settings, []byte("later import"))
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := Transact(t.Context(), path, func(current *Transaction) error {
				data, err := current.Read(Settings)
				if err != nil || string(data) != "later import" {
					t.Fatal("recovery overwrote newer settings", string(data), err)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(filepath.Join(StateDirectory(path), commitName)); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("commit was not cleaned", err)
			}
		})
	}
}

func TestTransactionCommitsCheckpointAndInstallation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	if err := Transact(t.Context(), path, func(tx *Transaction) error {
		if err := tx.Put("setup/operation.json", []byte("approval")); err != nil {
			return err
		}
		data, err := tx.Read("setup/operation.json")
		if err != nil || string(data) != "approval" {
			t.Fatal(err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := Transact(t.Context(), path, func(tx *Transaction) error {
		if err := tx.Put(Settings, []byte("installed")); err != nil {
			return err
		}
		if err := tx.Delete("setup/operation.json"); err != nil {
			return err
		}
		if _, err := tx.Read("setup/operation.json"); !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestRejectedTransactionAndCancelledLockDoNotPublish(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	original := []byte("original")
	if err := Write(t.Context(), path, original); err != nil {
		t.Fatal(err)
	}
	failure := errors.New("rejected")
	err := Transact(t.Context(), path, func(tx *Transaction) error {
		if err := tx.Put(Settings, []byte("uncommitted")); err != nil {
			return err
		}
		return failure
	})
	if !errors.Is(err, failure) {
		t.Fatal(err)
	}
	after, err := os.ReadFile(path)
	if err != nil || string(after) != string(original) {
		t.Fatal("callback failure changed settings", err)
	}
	if err := WithLock(t.Context(), path, func() error {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		return Transact(ctx, path, func(*Transaction) error { t.Fatal("cancelled transaction ran"); return nil })
	}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestInvalidRecoveryLogCannotEscapeOrPartiallyApply(t *testing.T) {
	for _, changes := range [][]mutation{
		{{Name: Settings, Data: []byte("bad"), StageID: rand.Text()}, {Name: "../outside", Delete: true}},
		{{Name: Settings, Data: []byte("bad"), StageID: rand.Text()}, {Name: Settings, Data: []byte("duplicate"), StageID: rand.Text()}},
		{{Name: Settings, StageID: "../outside"}, {Name: "setup/a.json", Delete: true}},
		{{Name: Settings}, {Name: "setup/a.json", Delete: true}},
		{{Name: Settings, Delete: true}, {Name: "setup/a.json", Delete: true}},
	} {
		path := filepath.Join(t.TempDir(), "config.json")
		if err := Write(t.Context(), path, []byte("original")); err != nil {
			t.Fatal(err)
		}
		data, _ := json.Marshal(changes)
		if err := Write(t.Context(), filepath.Join(StateDirectory(path), commitName), data); err != nil {
			t.Fatal(err)
		}
		if err := Transact(t.Context(), path, func(*Transaction) error { t.Fatal("invalid commit admitted reader"); return nil }); err == nil {
			t.Fatal("invalid recovery log accepted")
		}
		data, _ = os.ReadFile(path)
		if string(data) != "original" {
			t.Fatal("partially applied an invalid commit")
		}
	}
}

func TestFailedPublicationCannotReplaySettings(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "config.json")
	// A directory at the destination causes publication to fail before replacing it.
	if err := os.Mkdir(path, privateDirectoryMode); err != nil {
		t.Fatal(err)
	}
	err := Transact(t.Context(), path, func(tx *Transaction) error {
		if err := tx.Put(Settings, []byte("installed")); err != nil {
			return err
		}
		return tx.Put("setup/operation.json", []byte("completed"))
	})
	if err == nil {
		t.Fatal("publication to directory succeeded")
	}
	if _, err := os.Stat(filepath.Join(StateDirectory(path), commitName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("unpublished transaction can be replayed", err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := Transact(t.Context(), path, func(tx *Transaction) error {
		for _, name := range []string{Settings, "setup/operation.json"} {
			if _, err := tx.Read(name); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("failed save reappeared", name, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestOrdinarySettingsReadRequiresNoWritableState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	if err := Write(t.Context(), path, []byte("settings")); err != nil {
		t.Fatal(err)
	}
	data, err := ReadSettings(t.Context(), path)
	if err != nil || string(data) != "settings" {
		t.Fatal(data, err)
	}
	if _, err := os.Stat(path + ".lock"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("read created lock", err)
	}
	if _, err := os.Stat(StateDirectory(path)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("read created runtime state", err)
	}
}

func TestReadIsLockFreeReadOnlyAndHonorsCancelDuringRecovery(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	if err := Write(t.Context(), path, []byte("settings")); err != nil {
		t.Fatal(err)
	}
	if err := Read(t.Context(), path, func(tx *Transaction) error {
		if err := tx.Put(Settings, []byte("mutated")); err == nil {
			t.Fatal("read transaction admitted Put")
		}
		if err := tx.Delete(CommunityEligibility); err == nil {
			t.Fatal("read transaction admitted Delete")
		}
		data, err := tx.Read(Settings)
		if err != nil || string(data) != "settings" {
			t.Fatalf("read=%q err=%v", data, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path + ".lock"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("lock-free read created lock file", err)
	}

	// Lock-free read must not block while another writer holds the lock.
	locked := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- WithLock(t.Context(), path, func() error {
			close(locked)
			<-release
			return nil
		})
	}()
	<-locked
	if err := Read(t.Context(), path, func(tx *Transaction) error {
		data, err := tx.Read(Settings)
		if err != nil || string(data) != "settings" {
			t.Fatalf("contended read=%q err=%v", data, err)
		}
		return nil
	}); err != nil {
		close(release)
		t.Fatal(err)
	}

	// Recovery must acquire the same lock as a writer and honor cancellation.
	changes := []mutation{{Name: CommunityEligibility, Data: []byte("{}")}, {Name: Settings, Data: []byte("recovered"), StageID: rand.Text()}}
	if err := Write(t.Context(), path, []byte("recovered")); err != nil {
		close(release)
		t.Fatal(err)
	}
	commitData, _ := json.Marshal(changes)
	if err := Write(t.Context(), filepath.Join(StateDirectory(path), commitName), commitData); err != nil {
		close(release)
		t.Fatal(err)
	}
	waitCtx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	if err := Read(waitCtx, path, func(*Transaction) error {
		t.Fatal("timed-out recovery read ran callback")
		return nil
	}); !errors.Is(err, context.DeadlineExceeded) {
		close(release)
		t.Fatalf("contended recovery err=%v, want context.DeadlineExceeded", err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := Read(t.Context(), path, func(tx *Transaction) error {
		if err := tx.Put(Settings, []byte("mutated")); err == nil {
			t.Fatal("recovery read transaction admitted Put")
		}
		data, err := tx.Read(Settings)
		if err != nil || string(data) != "recovered" {
			t.Fatalf("recovered read=%q err=%v", data, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestReadDoesNotEscalateOnInvalidPathStatError(t *testing.T) {
	badPath := filepath.Join(t.TempDir(), "bad\x00config.json")
	err := Read(t.Context(), badPath, func(*Transaction) error {
		t.Fatal("callback ran for invalid path")
		return nil
	})
	if err == nil {
		t.Fatal("Read succeeded for path containing NUL byte")
	}
	pathErr, ok := errors.AsType[*fs.PathError](err)
	if !ok {
		t.Fatalf("err=%T (%v), want *fs.PathError", err, err)
	}
	if pathErr.Path != badPath {
		t.Fatalf("PathError.Path = %q, want %q (must not fall through to .lock or expose commit.json)", pathErr.Path, badPath)
	}
}

func TestRecoverFailsClosedOnNonRegularAndStatError(t *testing.T) {
	t.Run("directory commit log reports ErrCorruptCommit without modifying settings", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "config.json")
		if err := Write(t.Context(), path, []byte("original")); err != nil {
			t.Fatal(err)
		}
		commitPath := filepath.Join(StateDirectory(path), commitName)
		if err := os.MkdirAll(commitPath, privateDirectoryMode); err != nil {
			t.Fatal(err)
		}

		_, err := ReadSettings(t.Context(), path)
		if !errors.Is(err, ErrCorruptCommit) {
			t.Fatalf("ReadSettings() err = %v, want ErrCorruptCommit", err)
		}
		pathErr, ok := errors.AsType[*fs.PathError](err)
		if !ok || pathErr.Path != commitPath {
			t.Fatalf("ReadSettings() path error = %#v, want Path=%q", pathErr, commitPath)
		}
		err = Transact(t.Context(), path, func(*Transaction) error {
			t.Fatal("callback ran despite non-regular commit directory")
			return nil
		})
		if !errors.Is(err, ErrCorruptCommit) {
			t.Fatalf("Transact() err = %v, want ErrCorruptCommit", err)
		}
		data, readErr := os.ReadFile(path)
		if readErr != nil || string(data) != "original" {
			t.Fatalf("settings = (%q, %v), want original", data, readErr)
		}
	})

	t.Run("stat failure fails closed without applying or removing commit", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "config.json")
		if err := Write(t.Context(), path, []byte("original")); err != nil {
			t.Fatal(err)
		}
		changes := []mutation{{Name: Settings, Data: []byte("updated"), StageID: rand.Text()}, {Name: CommunityEligibility, Data: []byte("{}")}}
		commitData, _ := json.Marshal(changes)
		commitPath := filepath.Join(StateDirectory(path), commitName)
		if err := Write(t.Context(), commitPath, commitData); err != nil {
			t.Fatal(err)
		}

		statFailure := &fs.PathError{Op: "stat", Path: commitPath, Err: fs.ErrInvalid}
		tx := &Transaction{path: path}
		err := tx.recoverWith(t.Context(), func(string) (*os.File, error) {
			return nil, statFailure
		})
		if !errors.Is(err, statFailure) || errors.Is(err, ErrCorruptCommit) {
			t.Fatalf("recoverWith() err = %v, want exact stat failure (not ErrCorruptCommit)", err)
		}
		data, readErr := os.ReadFile(path)
		if readErr != nil || string(data) != "original" {
			t.Fatalf("settings mutated after stat failure: (%q, %v)", data, readErr)
		}
		if _, statErr := os.Stat(commitPath); statErr != nil {
			t.Fatalf("commit log disappeared after stat failure: %v", statErr)
		}
	})
}
