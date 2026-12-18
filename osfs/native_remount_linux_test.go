//go:build linux

package osfs

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/core/transfer/receivecontract"
)

type remountEvidence struct {
	Stage      [2]uint64
	ResultRoot [2]uint64
}

// The CI harness unmounts a disposable FAT/exFAT image between process phases.
// Ordinary short tests skip this test rather than requiring mount privileges.
func TestPortableFilesystemRemount(t *testing.T) {
	root := os.Getenv("WINDSHARE_REMOUNT_ROOT")
	if root == "" {
		t.Skip("requires the isolated filesystem image harness")
	}
	phase := os.Getenv("WINDSHARE_REMOUNT_PHASE")
	switch phase {
	case "create":
		var previous remountEvidence
		for _, action := range []string{"resume", "discard"} {
			path := filepath.Join(root, action)
			if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("image fixture already exists")
			}
			_, intent := pausedPortableFileAt(t, path, 8)
			mutateRemountDirectory(t, path)
			result := nativeDirectTreeResultRoot(t, path, intent)
			mutateRemountDirectory(t, result)
			if action == "resume" {
				previous = remountEvidence{
					Stage:      remountIdentity(t, onlyPortableStage(t, path)),
					ResultRoot: remountIdentity(t, result),
				}
			}
		}
		encoded, err := json.Marshal(previous)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "identity.json"), encoded, 0o600); err != nil {
			t.Fatal(err)
		}
	case "recover":
		var previous remountEvidence
		encoded, err := os.ReadFile(filepath.Join(root, "identity.json"))
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(encoded, &previous); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(root, "resume")
		result := filepath.Join(path, receivecontract.DefaultResultRootName)
		current := remountEvidence{
			Stage:      remountIdentity(t, onlyPortableStage(t, path)),
			ResultRoot: remountIdentity(t, result),
		}
		t.Logf("native identity before remount=%+v after remount=%+v", previous, current)
		if previous.Stage == current.Stage || previous.ResultRoot[1] == current.ResultRoot[1] {
			t.Fatal("remount did not change both stage identity and result directory inode")
		}
		checkRemountReplacement(t, path, result)
		for _, action := range []string{"resume", "discard"} {
			t.Run(action, func(t *testing.T) { recoverRemountedOperation(t, filepath.Join(root, action), action) })
		}
	case "finish":
		recoverRemountedOperation(t, filepath.Join(root, "resume"), "finish")
	default:
		t.Fatalf("unknown remount test phase %q", phase)
	}
}

func remountIdentity(t *testing.T, path string) [2]uint64 {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	stat := info.Sys().(*syscall.Stat_t)
	return [2]uint64{stat.Dev, stat.Ino}
}

func checkRemountReplacement(t *testing.T, root, result string) {
	t.Helper()
	// A no-op identity check would also survive a remount, but would mix
	// remaining downloads into an unrelated folder at the reserved name.
	saved := result + ".saved"
	if err := os.Rename(result, saved); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(result, 0o700); err != nil {
		t.Fatal(err)
	}
	recoverRemountedOperation(t, root, "replacement")
	if err := os.Remove(result); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(saved, result); err != nil {
		t.Fatal(err)
	}
}

func recoverRemountedOperation(t *testing.T, root, action string) {
	t.Helper()
	ctx := context.Background()
	authority, err := NewOutputAuthority(OutputConfig{RootPath: root})
	if err != nil {
		t.Fatal(err)
	}
	defer authority.Close()
	if err := authority.PrepareDestination(ctx); err != nil {
		t.Fatalf("remount recovery admission: %v", err)
	}
	rules, err := transfer.NewSelectionRules(true, nil)
	if err != nil {
		t.Fatal(err)
	}
	selection, err := transfer.NewSelectionSpec(coverageC6Identity[catalog.ShareInstance](0x61),
		coverageC6Identity[catalog.DirectoryID](0x62), rules)
	if err != nil {
		t.Fatal(err)
	}
	lookup, err := authority.SelectOperation(ctx, selection, receivecontract.AutomaticOperation())
	if action == "replacement" {
		if err != nil || lookup.Kind() != OutputLookupNeedsAttention || lookup.Attention() != OutputAttentionDestination {
			t.Fatalf("replacement directory: kind=%v reason=%v error=%v", lookup.Kind(), lookup.Attention(), err)
		}
		return
	}
	if err != nil || lookup.Kind() != OutputLookupReopened {
		t.Fatalf("lost operation after remount: kind=%v reason=%v error=%v", lookup.Kind(), lookup.Attention(), err)
	}
	intent, ok := lookup.Operation().ReceiveIntent()
	if !ok {
		t.Fatal("retained operation lost its intent")
	}
	if action == "discard" {
		stage := onlyPortableStage(t, root)
		if err := authority.Close(); err != nil {
			t.Fatal(err)
		}
		recoveryAuthority := NewRecoveryAuthority(RecoveryConfig{RootPath: root})
		result, err := recoveryAuthority.Discard(ctx, intent.OperationID(), receivecontract.DiscardAllowProgressLoss)
		if err != nil || result.State() != RecoveryOperationDiscarded {
			t.Fatalf("remount discard: %+v %v", result, err)
		}
		if _, err := os.Stat(stage); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("owned partial remains: %v", err)
		}
		assertRemountRetirement(t, root, nativeDirectTreeResultRoot(t, root, intent), false)
		return
	}
	session, err := lookup.Operation().OpenDirectTree(ctx, intent)
	if err != nil {
		t.Fatal(err)
	}
	admission := admitRetainedCandidateRoot(t, session, intent, 0x62)
	file := nativeDirectTreeTestFile(t, session, intent, 0x63, "file.bin", 8, admission)
	start, err := session.BeginFile(ctx, file)
	if err != nil {
		t.Fatal(err)
	}
	if action == "finish" {
		settlement, ok := start.ImmediateSettlement()
		if !ok || settlement.Kind() != transfer.FilePreviouslyPublished {
			t.Fatalf("second remount lost delivery history: %v", start)
		}
		if _, err := session.FinalizeDirectory(ctx, admission); err != nil {
			t.Fatal(err)
		}
		if _, err := session.FinalizeTree(ctx, transfer.TreeFinalization{Outcome: transfer.DirectTreeOutcomeSuccess}); err != nil {
			t.Fatal(err)
		}
		if err := authority.Close(); err != nil {
			t.Fatal(err)
		}
		assertRemountRetirement(t, root, nativeDirectTreeResultRoot(t, root, intent), true)
		return
	}
	tx, ranges, ok := start.Transaction()
	if !ok || len(ranges.Ranges().Ranges()) != 1 || ranges.Ranges().Ranges()[0].End != 4 {
		t.Fatal("remount lost persisted ranges")
	}
	if err := tx.WriteRange(ctx, 4, []byte("done")); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := session.PauseTree(ctx); err != nil {
		t.Fatal(err)
	}
	if err := authority.Close(); err != nil {
		t.Fatal(err)
	}
	actual, err := os.ReadFile(filepath.Join(nativeDirectTreeResultRoot(t, root, intent), "file.bin"))
	if err != nil || string(actual) != "datadone" {
		t.Fatalf("published payload: %q %v", actual, err)
	}
}
