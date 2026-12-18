//go:build windows || linux || darwin

package output

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/core/transfer/receivecontract"
)

const retrySeed = 0x51
const retryLeaf = "retry.bin"

type stagedDownload struct {
	root, part, final string
	auth              *Authority
	session           *Session
	file              transfer.MaterializationFile
}

func newStagedDownload(t *testing.T, size uint64) *stagedDownload {
	t.Helper()
	root := t.TempDir()
	auth, s, intent, dir := openTestResultRootSession(t, root, retrySeed)
	file := testMaterializationFile(t, s, intent, retrySeed+2, retryLeaf, size, dir)
	d := &stagedDownload{
		root: root, auth: auth, session: s, file: file,
		part:  filepath.Join(s.op.opDir.Path(), partFileName(file.Descriptor().FileID(), file.Target().Locator().Digest())),
		final: filepath.Join(s.op.resultDir.Path(), retryLeaf),
	}
	t.Cleanup(func() {
		// A fault-injection test can leave the last session unable to flush.
		_, _ = d.session.PauseTree(t.Context())
		_ = d.auth.Close()
	})
	return d
}

func (d *stagedDownload) reopen(t *testing.T, size uint64) {
	t.Helper()
	// I/O failures injected on the old authority end with that session.
	d.reopenWithIdentity(t, size, nil, diagnostics.Sink{})
}

func (d *stagedDownload) reopenWithIdentity(
	t *testing.T,
	size uint64,
	identify func(*os.File) (nativeObjectID, error),
	sink diagnostics.Sink,
) {
	t.Helper()
	ctx := t.Context()
	d.pauseAndClose(t)
	auth, err := New(Config{RootPath: d.root, Diagnostics: sink})
	if err != nil {
		t.Fatal(err)
	}
	if identify != nil {
		auth.identifyFile = identify
	}
	d.auth = auth
	if err := auth.PrepareDestination(ctx); err != nil {
		t.Fatal(err)
	}
	lookup, err := auth.SelectOperation(ctx, testSelectionSpec(t, retrySeed), receivecontract.AutomaticOperation())
	if err != nil || lookup.Kind() != LookupReopened {
		t.Fatalf("reopen = (%v, %v)", lookup.Kind(), err)
	}
	intent, _ := lookup.Operation().ReceiveIntent()
	s, err := auth.OpenOperation(ctx, lookup.Operation())
	if err != nil {
		t.Fatal(err)
	}
	d.session = s.(*Session)
	dir := testAdmitRoot(t, s, intent, retrySeed+1)
	d.file = testMaterializationFile(t, s, intent, retrySeed+2, retryLeaf, size, dir)
}

func (d *stagedDownload) begin(t *testing.T, wantBytes uint64) transfer.FileTransaction {
	t.Helper()
	start, err := d.session.BeginFile(t.Context(), d.file)
	if err != nil {
		t.Fatal(err)
	}
	tx, verified, ok := start.Transaction()
	if !ok {
		settled, _ := start.ImmediateSettlement()
		_, reason, _ := settled.ItemBlock()
		t.Fatalf("expected transaction, got %v, %s", settled.Kind(), reason.DiagnosticName())
	}
	if got := rangeTotalBytes(verified.Ranges().Ranges()); got != wantBytes {
		t.Fatalf("resumed %d bytes, want %d", got, wantBytes)
	}
	d.part = filepath.Join(d.session.op.opDir.Path(), tx.(*fileTransaction).stage.Name())
	return tx
}

func (d *stagedDownload) pauseAndClose(t *testing.T) {
	t.Helper()
	if _, err := d.session.PauseTree(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := d.auth.Close(); err != nil {
		t.Fatal(err)
	}
}

func (d *stagedDownload) replacePausedStage(t *testing.T, original, replacement string) partialEntry {
	t.Helper()
	ctx := t.Context()
	tx := d.begin(t, 0)
	if err := tx.WriteRange(ctx, 0, []byte(original)); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Pause(ctx); err != nil {
		t.Fatal(err)
	}
	p, ok := d.session.op.journal.lookupPartial(d.file.MaterializationRelativePath().String())
	if !ok || p.PartName != filepath.Base(d.part) {
		t.Fatal("missing checkpoint for paused writer")
	}
	// Keeping the original alive prevents its native ID from being recycled.
	if err := os.Rename(d.part, filepath.Join(d.root, "moved")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(d.part, []byte(replacement), privateFileMode); err != nil {
		t.Fatal(err)
	}
	d.reopen(t, d.file.Descriptor().ExactSize())
	return p
}
