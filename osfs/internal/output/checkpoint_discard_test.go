//go:build windows || linux || darwin

package output

import (
	"context"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/core/transfer/receivecontract"
)

func TestDiscardMatchingIsolatesWritersAndInvalidJournals(t *testing.T) {
	root := t.TempDir()
	_, first, _ := createPausedNamedSingleFileOp(t, root, 0x11, "first.bin")
	writer, _, busy, _ := openActiveNamedSingleFileOp(t, root, 0x21, "busy.bin")
	defer writer.Close()
	_, broken, _ := createPausedNamedSingleFileOp(t, root, 0x31, "broken.bin")
	_, second, _ := createPausedNamedSingleFileOp(t, root, 0x41, "second.bin")
	_, unrelated, _ := createPausedNamedSingleFileOp(t, root, 0x51, "other.bin")
	path := func(intent transfer.ReceiveIntent) string {
		return filepath.Join(root, ControlDirName, hex.EncodeToString(intent.OperationID().Bytes()))
	}
	// The first record still matches, but full replay must reject the task.
	f, err := os.OpenFile(filepath.Join(path(broken), journalFileName), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteString("corrupt record\n")
	if err = errors.Join(err, f.Close()); err != nil {
		t.Fatal(err)
	}
	published := filepath.Join(root, "first.bin")
	if err := os.WriteFile(published, []byte("keep"), privateFileMode); err != nil {
		t.Fatal(err)
	}

	authority, local, current, _ := openActiveNamedSingleFileOp(t, root, 0x61, "current.bin")
	defer authority.Close()
	got := make(map[receivecontract.OperationID]transfer.CheckpointDisposition)
	match := func(c transfer.Checkpoint) bool { return c.Operation != unrelated.OperationID() }
	err = authority.DiscardMatching(t.Context(), match, func(r transfer.CheckpointDiscard) {
		if r.Err != nil || got[r.Operation] != 0 {
			t.Fatalf("duplicate or failed discard: %+v", r)
		}
		got[r.Operation] = r.Disposition
	})
	if err != nil || !local.Idle() || len(got) != 4 || got[first.OperationID()] != transfer.CheckpointRemoved ||
		got[second.OperationID()] != transfer.CheckpointRemoved || got[busy.OperationID()] != transfer.CheckpointBusy ||
		got[broken.OperationID()] != transfer.CheckpointUnverified {
		t.Fatalf("outcomes=%v err=%v", got, err)
	}
	for _, kept := range []transfer.ReceiveIntent{busy, broken, current, unrelated} {
		if _, err := os.Stat(filepath.Join(path(kept), journalFileName)); err != nil {
			t.Fatal(err)
		}
	}
	for _, removed := range []transfer.ReceiveIntent{first, second} {
		if _, err := os.Stat(path(removed)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("scratch still present: %v", err)
		}
	}
	if data, err := os.ReadFile(published); err != nil || string(data) != "keep" {
		t.Fatalf("published file changed: %q %v", data, err)
	}
}

func TestDiscardMatchingRechecksOwnershipBeforeReplay(t *testing.T) {
	root := t.TempDir()
	_, intent, _ := createPausedNamedSingleFileOp(t, root, 0x11, "first.bin")
	a := newBoundAuthority(t, root)
	defer a.Close()
	seen := false
	err := a.DiscardMatching(t.Context(), func(c transfer.Checkpoint) bool {
		// Simulate losing authorization between enumeration and the locked read.
		first := !seen
		seen = true
		return first
	}, func(r transfer.CheckpointDiscard) {
		if r.Disposition != transfer.CheckpointUnverified || r.Err != nil {
			t.Fatalf("lost authorization: %+v", r)
		}
	})
	if err != nil || !seen {
		t.Fatalf("scan=%t err=%v", seen, err)
	}
	reopened, err := a.SelectOperation(t.Context(), intent.SelectionSpec(), receivecontract.AutomaticOperation())
	if err != nil || reopened.Kind() != LookupReopened {
		t.Fatalf("checkpoint not reusable: %v %v", reopened.Kind(), err)
	}
}

func TestDiscardMatchingCancellationAndMissingDestination(t *testing.T) {
	root := t.TempDir()
	missing := filepath.Join(root, "missing")
	a, err := New(Config{RootPath: missing, CreateRoot: true})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if err := a.PrepareDestination(t.Context()); err != nil {
		t.Fatal(err)
	}
	match := func(transfer.Checkpoint) bool { return true }
	unexpected := func(transfer.CheckpointDiscard) { t.Fatal("unexpected cleanup") }
	if err := a.DiscardMatching(t.Context(), match, unexpected); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(missing); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("preflight materialized a directory: %v", err)
	}
	createPausedNamedSingleFileOp(t, root, 0x11, "first.bin")
	createPausedNamedSingleFileOp(t, root, 0x21, "second.bin")
	owner := newBoundAuthority(t, root)
	defer owner.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	count := 0
	err = owner.DiscardMatching(ctx, match, func(r transfer.CheckpointDiscard) {
		if r.Disposition != transfer.CheckpointRemoved {
			t.Fatalf("cleanup=%+v", r)
		}
		count++
		cancel()
	})
	if !errors.Is(err, context.Canceled) || count != 1 {
		t.Fatalf("removed=%d err=%v", count, err)
	}
}
