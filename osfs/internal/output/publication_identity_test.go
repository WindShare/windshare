//go:build windows || linux || darwin

package output

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/core/transfer/receivecontract"
)

func TestPublicationRejectsDisplacedStage(t *testing.T) {
	const seed = 0x41
	const name = "item.bin"
	payload := makePatternPayload(32*1024, seed)
	for _, tc := range []struct {
		name                  string
		replacement           []byte
		checkpoint, collision bool
	}{
		{name: "short", replacement: []byte{1}},
		{name: "same length", replacement: makePatternPayload(len(payload), seed+1)},
		{name: "moved without replacement"},
		{name: "identical bytes after fingerprint", replacement: payload, checkpoint: true},
		{name: "replacement with occupied destination", replacement: payload, collision: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			root := t.TempDir()
			auth, session, intent, dir := openTestResultRootSession(t, root, seed)
			defer auth.Close()
			defer session.PauseTree(ctx)
			file := testMaterializationFile(t, session, intent, seed+2, name, uint64(len(payload)), dir)
			start, err := session.BeginFile(ctx, file)
			if err != nil {
				t.Fatal(err)
			}
			tx, _, ok := start.Transaction()
			if !ok {
				t.Fatal("missing transaction")
			}
			if err = tx.WriteRange(ctx, 0, payload); err != nil {
				t.Fatal(err)
			}
			part := filepath.Join(session.op.opDir.Path(), partFileName(file.Descriptor().FileID(), file.Target().Locator().Digest()))
			moved := filepath.Join(root, "moved.bin")
			final := filepath.Join(session.op.resultDir.Path(), name)
			if tc.collision {
				if err := os.WriteFile(final, []byte("existing"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			displace := func() error {
				if err := os.Rename(part, moved); err != nil {
					return err
				}
				if tc.replacement != nil {
					return os.WriteFile(part, tc.replacement, 0600)
				}
				return nil
			}
			if tc.checkpoint {
				if _, err := tx.Checkpoint(ctx); err != nil {
					t.Fatal(err)
				}
				// Swapping after fingerprinting also exercises the interval spent syncing the intent.
				session.op.journal.appendHook = func(kind string) error {
					if kind == "publishing" {
						session.op.journal.appendHook = nil
						return displace()
					}
					return nil
				}
			} else if err := displace(); err != nil {
				t.Fatal(err)
			}
			settled, err := tx.Commit(ctx)
			session.op.journal.appendHook = nil
			if err != nil {
				t.Fatal(err)
			}
			checkBlock := func(s transfer.FileSettlement) {
				t.Helper()
				_, reason, ok := s.ItemBlock()
				if !ok || reason != transfer.ItemBlockOwnedObjectUnknown {
					t.Fatalf("settlement %v reason %v, want ownership block", s.Kind(), reason)
				}
			}
			checkBlock(settled)
			if _, exists, err := session.LookupDelivery(ctx, file.Descriptor().FileID(), name); err != nil || exists {
				t.Fatalf("delivery receipt = %t, %v", exists, err)
			}
			checkFile := func(path string, want []byte) {
				t.Helper()
				data, err := os.ReadFile(path)
				if want == nil && errors.Is(err, fs.ErrNotExist) {
					return
				}
				if err != nil || want == nil || !bytes.Equal(data, want) {
					t.Fatalf("unexpected file at %s (%d bytes, %v)", path, len(data), err)
				}
			}
			checkFile(moved, payload)
			checkFile(part, tc.replacement)
			if tc.collision {
				checkFile(final, []byte("existing"))
			} else {
				checkFile(final, nil)
			}
			sibling := testMaterializationFile(t, session, intent, seed+3, "other.bin", 0, dir)
			other, err := session.BeginFile(ctx, sibling)
			if err != nil {
				t.Fatal(err)
			}
			siblingTx, _, ok := other.Transaction()
			if !ok {
				t.Fatal("sibling blocked")
			}
			if s, err := siblingTx.Commit(ctx); err != nil || s.Kind() != transfer.FilePublished {
				t.Fatalf("sibling commit = %v, %v", s.Kind(), err)
			}
			if _, err = session.PauseTree(ctx); err != nil {
				t.Fatal(err)
			}
			if err = auth.Close(); err != nil {
				t.Fatal(err)
			}

			reopened, err := New(Config{RootPath: root})
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			if err = reopened.PrepareDestination(ctx); err != nil {
				t.Fatal(err)
			}
			lookup, err := reopened.SelectOperation(ctx, testSelectionSpec(t, seed), receivecontract.AutomaticOperation())
			if err != nil || lookup.Kind() != LookupReopened {
				t.Fatalf("reopen = %v, %v", lookup.Kind(), err)
			}
			retry, err := reopened.OpenOperation(ctx, lookup.Operation())
			if err != nil {
				t.Fatal(err)
			}
			defer retry.PauseTree(ctx)
			retriedFile := testMaterializationFile(t, retry, intent, seed+2, name, uint64(len(payload)), testAdmitRoot(t, retry, intent, seed+1))
			retryStart, err := retry.BeginFile(ctx, retriedFile)
			if err != nil {
				t.Fatal(err)
			}
			if tc.replacement != nil {
				result, _ := retryStart.ImmediateSettlement()
				checkBlock(result)
				checkFile(part, tc.replacement)
			} else if _, ranges, ok := retryStart.Transaction(); !ok || !ranges.Ranges().IsEmpty() {
				t.Fatal("missing stage should restart without stale ranges")
			}
		})
	}
}
