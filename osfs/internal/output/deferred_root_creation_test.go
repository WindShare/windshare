//go:build windows || linux || darwin

package output

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/osfs/internal/containerfs"
)

func bindDeferredRoot(t *testing.T, rootPath string, sink diagnostics.Sink) *Authority {
	t.Helper()
	authority, err := New(Config{RootPath: rootPath, CreateRoot: true, Diagnostics: sink})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = authority.Close() })
	if err := authority.PrepareDestination(context.Background()); err != nil {
		t.Fatalf("PrepareDestination: %v", err)
	}
	return authority
}

func requireCorrelatedDeferredRejection(
	t *testing.T,
	stream *diagnostics.Stream,
	wantReason DestinationBindingReason,
	forbiddenSubstring string,
) {
	t.Helper()
	_ = stream.Close()
	var preflightedID, rejectedID string
	for rec := range stream.Records() {
		if rec.Name() != "filesystem_output" {
			continue
		}
		if forbiddenSubstring != "" {
			raw, err := json.Marshal(rec.Payload())
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(raw), forbiddenSubstring) {
				t.Fatalf("trace leaked host path: %s", raw)
			}
		}
		opName := rec.Payload().Get("runtime_operation").Text()
		decision := rec.Payload().Get("runtime_decision").Text()
		switch {
		case opName == "preflight_destination" && decision == "deferred":
			preflightedID = rec.Correlation().Get("destination_binding_id").Text()
		case opName == "admit_destination" &&
			decision == "rejected" &&
			rec.Payload().Get("failure_stage").Text() == "destination_binding" &&
			rec.Payload().Get("destination_binding_reason").Text() == wantReason.String():
			rejectedID = rec.Correlation().Get("destination_binding_id").Text()
		}
	}
	if preflightedID == "" || rejectedID == "" || preflightedID != rejectedID {
		t.Fatalf(
			"deferred rejection binding IDs preflighted=%q rejected=%q (wantReason=%q); want identical non-empty IDs",
			preflightedID, rejectedID, wantReason,
		)
	}
}

func requireAbsent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("%s exists (err=%v); deferred destination must stay absent until an operation starts", path, err)
	}
}

func requireDirectory(t *testing.T, path string) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() {
		t.Fatalf("%s: want an existing directory, got err=%v", path, err)
	}
}

func createSingleFileOperation(t *testing.T, authority *Authority, seed byte) (*Operation, error) {
	t.Helper()
	ctx := context.Background()
	lookup, err := authority.SelectOperation(ctx, testSelectionSpec(t, seed), receivecontract.AutomaticOperation())
	if err != nil || lookup.Kind() != LookupCreateReady {
		t.Fatalf("select = (%v, %v)", lookup.Kind(), err)
	}
	art, err := receivecontract.NewSingleFileDirectoryTree(testID16[catalog.FileID](seed+2), "a.txt", "a.txt")
	if err != nil {
		t.Fatal(err)
	}
	return authority.CreateOperation(ctx, lookup, art)
}

func TestDeferredRootNotCreatedUntilOperationStarts(t *testing.T) {
	t.Parallel()

	t.Run("bind and close leaves nearest ancestor untouched", func(t *testing.T) {
		t.Parallel()
		base := t.TempDir()
		oldTime := time.Now().Add(-time.Hour).Truncate(time.Second)
		if err := os.Chtimes(base, oldTime, oldTime); err != nil {
			t.Fatal(err)
		}
		before, err := os.Stat(base)
		if err != nil {
			t.Fatal(err)
		}
		authority := bindDeferredRoot(t, filepath.Join(base, "n", "a", "b"), diagnostics.Sink{})
		requireAbsent(t, filepath.Join(base, "n"))
		if err := authority.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		requireAbsent(t, filepath.Join(base, "n"))
		requireDirectory(t, base)
		entries, err := os.ReadDir(base)
		if err != nil || len(entries) != 0 {
			t.Fatalf("preflight left entries in ancestor: entries=%v err=%v", entries, err)
		}
		after, err := os.Stat(base)
		if err != nil {
			t.Fatal(err)
		}
		if !after.ModTime().Equal(before.ModTime()) {
			t.Fatalf("read-only preflight mutated ancestor mtime: before=%v after=%v", before.ModTime(), after.ModTime())
		}
	})

	t.Run("preexisting ancestor preserved", func(t *testing.T) {
		t.Parallel()
		base := t.TempDir()
		existing := filepath.Join(base, "n")
		if err := os.Mkdir(existing, 0o755); err != nil {
			t.Fatal(err)
		}
		authority := bindDeferredRoot(t, filepath.Join(existing, "a", "b"), diagnostics.Sink{})
		requireAbsent(t, filepath.Join(existing, "a"))
		if err := authority.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		requireAbsent(t, filepath.Join(existing, "a"))
		requireDirectory(t, existing)
	})

	t.Run("automatic select without create keeps root absent", func(t *testing.T) {
		t.Parallel()
		base := t.TempDir()
		authority := bindDeferredRoot(t, filepath.Join(base, "n", "a"), diagnostics.Sink{})
		lookup, err := authority.SelectOperation(context.Background(), testSelectionSpec(t, 11), receivecontract.AutomaticOperation())
		if err != nil || lookup.Kind() != LookupCreateReady {
			t.Fatalf("SelectOperation = (%v, %v), want LookupCreateReady", lookup.Kind(), err)
		}
		requireAbsent(t, filepath.Join(base, "n"))
		if err := authority.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		requireAbsent(t, filepath.Join(base, "n"))
	})

	t.Run("redownload select without create keeps root absent", func(t *testing.T) {
		t.Parallel()
		base := t.TempDir()
		authority := bindDeferredRoot(t, filepath.Join(base, "n", "a"), diagnostics.Sink{})
		lookup, err := authority.SelectOperation(context.Background(), testSelectionSpec(t, 13), receivecontract.RedownloadOperation())
		if err != nil || lookup.Kind() != LookupCreateReady {
			t.Fatalf("SelectOperation(Redownload) = (%v, %v), want LookupCreateReady", lookup.Kind(), err)
		}
		requireAbsent(t, filepath.Join(base, "n"))
		if err := authority.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		requireAbsent(t, filepath.Join(base, "n"))
	})

	t.Run("explicit operation lookup on missing root returns not found without creating root", func(t *testing.T) {
		t.Parallel()
		base := t.TempDir()
		authority := bindDeferredRoot(t, filepath.Join(base, "n", "a"), diagnostics.Sink{})
		selector, err := receivecontract.SelectOperationID(testID16[receivecontract.OperationID](15))
		if err != nil {
			t.Fatal(err)
		}
		lookup, err := authority.SelectOperation(context.Background(), testSelectionSpec(t, 15), selector)
		if err != nil || lookup.Kind() != LookupNotFound {
			t.Fatalf("SelectOperation(ByID) = (%v, %v), want LookupNotFound", lookup.Kind(), err)
		}
		requireAbsent(t, filepath.Join(base, "n"))
		if err := authority.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		requireAbsent(t, filepath.Join(base, "n"))
	})

	t.Run("caller-provided empty container preserved", func(t *testing.T) {
		t.Parallel()
		root := filepath.Join(t.TempDir(), "provided")
		if err := os.Mkdir(root, 0o755); err != nil {
			t.Fatal(err)
		}
		authority := bindDeferredRoot(t, root, diagnostics.Sink{})
		if err := authority.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		requireDirectory(t, root)
	})
}

func TestDeferredRootMaterializedOnCreatePreservedOnCloseAndResumable(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	base := filepath.Join(t.TempDir(), "secret-parent")
	if err := os.MkdirAll(base, 0o755); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(base, "nested", "dest")
	stream, err := diagnostics.NewStream(32, time.Now)
	if err != nil {
		t.Fatal(err)
	}

	authority := bindDeferredRoot(t, root, stream.Sink())
	requireAbsent(t, filepath.Join(base, "nested"))

	sel := testSelectionSpec(t, 21)
	lookup, err := authority.SelectOperation(ctx, sel, receivecontract.AutomaticOperation())
	if err != nil || lookup.Kind() != LookupCreateReady {
		t.Fatalf("SelectOperation = (%v, %v), want LookupCreateReady", lookup.Kind(), err)
	}
	requireAbsent(t, filepath.Join(base, "nested"))

	art, err := receivecontract.NewSingleFileDirectoryTree(testID16[catalog.FileID](23), "a.txt", "a.txt")
	if err != nil {
		t.Fatal(err)
	}
	op, err := authority.CreateOperation(ctx, lookup, art)
	if err != nil {
		t.Fatalf("CreateOperation: %v", err)
	}
	intent, ok := op.ReceiveIntent()
	if !ok {
		t.Fatal("missing intent on created operation")
	}
	requireDirectory(t, filepath.Join(root, ControlDirName))
	if err := authority.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	requireDirectory(t, filepath.Join(root, ControlDirName))

	_ = stream.Close()
	var preflightedID, materializedID string
	var admitCount int
	for rec := range stream.Records() {
		if rec.Name() != "filesystem_output" {
			continue
		}
		raw, err := json.Marshal(rec.Payload())
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), "secret-parent") || strings.Contains(string(raw), "nested") {
			t.Fatalf("trace leaked host path: %s", raw)
		}
		opName := rec.Payload().Get("runtime_operation").Text()
		decision := rec.Payload().Get("runtime_decision").Text()
		switch {
		case opName == "preflight_destination" && decision == "deferred":
			if rec.Payload().Get("capabilities").Present() {
				t.Fatalf("read-only preflight must not claim probed capabilities: %s", raw)
			}
			preflightedID = rec.Correlation().Get("destination_binding_id").Text()
		case opName == "admit_destination" && decision == "materialized":
			admitCount++
			if !rec.Payload().Get("capabilities").Get("safe_publish").Get("supported").Bool() {
				t.Fatalf("materialized admit_destination missing capability proof: %s", raw)
			}
			materializedID = rec.Correlation().Get("destination_binding_id").Text()
		case opName == "admit_destination":
			t.Fatalf("unexpected admit_destination record before OpenOperation: %s", raw)
		}
	}
	if preflightedID == "" || materializedID == "" || preflightedID != materializedID || admitCount != 1 {
		t.Fatalf("binding IDs preflighted=%q materialized=%q admitCount=%d; want identical non-empty IDs with 1 admit",
			preflightedID, materializedID, admitCount)
	}

	reopener, err := New(Config{RootPath: root, CreateRoot: false})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopener.Close() })
	if err := reopener.PrepareDestination(ctx); err != nil {
		t.Fatalf("reopen PrepareDestination: %v", err)
	}
	reopened, err := reopener.SelectOperation(ctx, sel, receivecontract.AutomaticOperation())
	if err != nil || reopened.Kind() != LookupReopened {
		t.Fatalf("reopen SelectOperation = (%v, %v), want LookupReopened", reopened.Kind(), err)
	}
	gotIntent, ok := reopened.Operation().ReceiveIntent()
	if !ok || gotIntent.OperationID() != intent.OperationID() {
		t.Fatalf("reopened operation = (%v, %t), want %v", gotIntent.OperationID(), ok, intent.OperationID())
	}
}

func TestConcurrentGetsOnMissingDestinationRoot(t *testing.T) {
	t.Parallel()

	t.Run("aborted peer does not interfere with active get", func(t *testing.T) {
		t.Parallel()
		base := t.TempDir()
		root := filepath.Join(base, "n", "a")
		first := bindDeferredRoot(t, root, diagnostics.Sink{})
		second := bindDeferredRoot(t, root, diagnostics.Sink{})

		if err := first.Close(); err != nil {
			t.Fatalf("first Close: %v", err)
		}
		requireAbsent(t, filepath.Join(base, "n"))

		if _, err := createSingleFileOperation(t, second, 41); err != nil {
			t.Fatalf("second get failed after first aborted: %v", err)
		}
		requireDirectory(t, filepath.Join(root, ControlDirName))
		if err := second.Close(); err != nil {
			t.Fatalf("second Close: %v", err)
		}
	})

	t.Run("select observes root and running operation materialized by peer", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		root := filepath.Join(t.TempDir(), "n", "a")
		first := bindDeferredRoot(t, root, diagnostics.Sink{})
		second := bindDeferredRoot(t, root, diagnostics.Sink{})

		op, err := createSingleFileOperation(t, first, 43)
		if err != nil {
			t.Fatalf("first CreateOperation: %v", err)
		}
		intent, _ := op.ReceiveIntent()

		lookup, err := second.SelectOperation(ctx, testSelectionSpec(t, 43), receivecontract.AutomaticOperation())
		if err != nil || lookup.Kind() != LookupAlreadyRunning || lookup.BlockingOperation() != intent.OperationID() {
			t.Fatalf("second SelectOperation = (kind=%v blocking=%v err=%v), want AlreadyRunning(%v)",
				lookup.Kind(), lookup.BlockingOperation(), err, intent.OperationID())
		}
	})

	t.Run("create rechecks uniqueness when peers select before materialization", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		root := filepath.Join(t.TempDir(), "n", "a")
		first := bindDeferredRoot(t, root, diagnostics.Sink{})
		second := bindDeferredRoot(t, root, diagnostics.Sink{})
		third := bindDeferredRoot(t, root, diagnostics.Sink{})

		sameSel := testSelectionSpec(t, 45)
		firstLookup, err := first.SelectOperation(ctx, sameSel, receivecontract.AutomaticOperation())
		if err != nil || firstLookup.Kind() != LookupCreateReady {
			t.Fatalf("first select = (%v, %v)", firstLookup.Kind(), err)
		}
		secondLookup, err := second.SelectOperation(ctx, sameSel, receivecontract.AutomaticOperation())
		if err != nil || secondLookup.Kind() != LookupCreateReady {
			t.Fatalf("second select = (%v, %v)", secondLookup.Kind(), err)
		}
		thirdLookup, err := third.SelectOperation(ctx, testSelectionSpec(t, 49), receivecontract.AutomaticOperation())
		if err != nil || thirdLookup.Kind() != LookupCreateReady {
			t.Fatalf("third select = (%v, %v)", thirdLookup.Kind(), err)
		}

		art1, err := receivecontract.NewSingleFileDirectoryTree(testID16[catalog.FileID](47), "a.txt", "a.txt")
		if err != nil {
			t.Fatal(err)
		}
		op1, err := first.CreateOperation(ctx, firstLookup, art1)
		if err != nil {
			t.Fatalf("first CreateOperation: %v", err)
		}
		intent1, _ := op1.ReceiveIntent()

		_, err = second.CreateOperation(ctx, secondLookup, art1)
		running, ok := errors.AsType[*AlreadyRunningError](err)
		if !ok || running == nil || running.Operation != intent1.OperationID() {
			t.Fatalf("second CreateOperation err = %v, want *AlreadyRunningError(%v)", err, intent1.OperationID())
		}

		art3, err := receivecontract.NewSingleFileDirectoryTree(testID16[catalog.FileID](51), "a.txt", "a.txt")
		if err != nil {
			t.Fatal(err)
		}
		op3, err := third.CreateOperation(ctx, thirdLookup, art3)
		if err != nil {
			t.Fatalf("third CreateOperation: %v", err)
		}
		intent3, _ := op3.ReceiveIntent()
		res1, _ := intent1.MaterializationPlan().DestinationReservation()
		res3, _ := intent3.MaterializationPlan().DestinationReservation()
		if res1.PhysicalName() == res3.PhysicalName() {
			t.Fatalf("concurrent distinct operations collided on %q", res1.PhysicalName())
		}
	})

	t.Run("nested child abort does not affect parent target", func(t *testing.T) {
		t.Parallel()
		base := t.TempDir()
		parentRoot := filepath.Join(base, "proj")
		childRoot := filepath.Join(parentRoot, "sub")
		child := bindDeferredRoot(t, childRoot, diagnostics.Sink{})
		parent := bindDeferredRoot(t, parentRoot, diagnostics.Sink{})

		if err := child.Close(); err != nil {
			t.Fatalf("child Close: %v", err)
		}
		if _, err := createSingleFileOperation(t, parent, 53); err != nil {
			t.Fatalf("parent CreateOperation: %v", err)
		}
		requireDirectory(t, filepath.Join(parentRoot, ControlDirName))
		requireAbsent(t, childRoot)
	})
}

func TestDeferredRootDetectsLateDestinationReplacement(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	cases := []struct {
		name           string
		selectFirst    bool
		redownload     bool
		replaceSegment string // "leaf" or "parent"
	}{
		{name: "leaf replaced before select", selectFirst: false, replaceSegment: "leaf"},
		{name: "parent replaced before select", selectFirst: false, replaceSegment: "parent"},
		{name: "leaf replaced before redownload select", selectFirst: false, redownload: true, replaceSegment: "leaf"},
		{name: "parent replaced before redownload select", selectFirst: false, redownload: true, replaceSegment: "parent"},
		{name: "leaf replaced before create", selectFirst: true, replaceSegment: "leaf"},
		{name: "parent replaced before create", selectFirst: true, replaceSegment: "parent"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			base := filepath.Join(t.TempDir(), "secret-late-parent")
			if err := os.MkdirAll(base, 0o755); err != nil {
				t.Fatal(err)
			}
			parent := filepath.Join(base, "n")
			leaf := filepath.Join(parent, "a")

			stream, err := diagnostics.NewStream(32, time.Now)
			if err != nil {
				t.Fatal(err)
			}
			authority := bindDeferredRoot(t, leaf, stream.Sink())

			selector := receivecontract.AutomaticOperation()
			if tc.redownload {
				selector = receivecontract.RedownloadOperation()
			}
			var lookup ActiveLookup
			if tc.selectFirst {
				lookup, err = authority.SelectOperation(ctx, testSelectionSpec(t, 61), selector)
				if err != nil || lookup.Kind() != LookupCreateReady {
					t.Fatalf("SelectOperation = (%v, %v)", lookup.Kind(), err)
				}
			}

			switch tc.replaceSegment {
			case "leaf":
				if err := os.MkdirAll(parent, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(leaf, []byte("file"), 0o600); err != nil {
					t.Fatal(err)
				}
			case "parent":
				if err := os.WriteFile(parent, []byte("file"), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			var opErr error
			if tc.selectFirst {
				art, err := receivecontract.NewSingleFileDirectoryTree(testID16[catalog.FileID](63), "a.txt", "a.txt")
				if err != nil {
					t.Fatal(err)
				}
				_, opErr = authority.CreateOperation(ctx, lookup, art)
			} else {
				_, opErr = authority.SelectOperation(ctx, testSelectionSpec(t, 61), selector)
			}
			if opErr == nil {
				t.Fatal("expected late destination replacement to fail")
			}
			diag, ok := DiagnosticFor(opErr)
			if !ok || diag.Stage != FailureDestinationBinding || diag.DestinationBinding != DestinationBindingNotADirectory {
				t.Fatalf("DiagnosticFor(%v) = (%+v, %t), want destination_binding/not_a_directory", opErr, diag, ok)
			}

			requireCorrelatedDeferredRejection(t, stream, DestinationBindingNotADirectory, "secret-late-parent")
		})
	}
}

func TestDeferredRootPreflightResolvesAncestorSymlink(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("Windows junction preflight is covered by TestWindowsDeferredRootPreflightAndLongPaths")
	}
	base := t.TempDir()
	realDir := filepath.Join(base, "real")
	if err := os.Mkdir(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	linkDir := filepath.Join(base, "link")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Fatal(err)
	}
	targetViaLink := filepath.Join(linkDir, "sub", "leaf")
	authority := bindDeferredRoot(t, targetViaLink, diagnostics.Sink{})
	requireAbsent(t, filepath.Join(realDir, "sub"))

	if _, err := createSingleFileOperation(t, authority, 71); err != nil {
		t.Fatalf("CreateOperation via symlinked ancestor: %v", err)
	}
	requireDirectory(t, filepath.Join(realDir, "sub", "leaf", ControlDirName))
}

func TestDeferredRootRejectsLateLeafAndIntermediateSymlinks(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("Windows late junction rejection is covered by TestWindowsDeferredRootPreflightAndLongPaths")
	}
	ctx := context.Background()
	base := t.TempDir()
	other := filepath.Join(base, "other")
	if err := os.MkdirAll(filepath.Join(other, "leaf"), 0o755); err != nil {
		t.Fatal(err)
	}

	leaf := filepath.Join(base, "target")
	authority := bindDeferredRoot(t, leaf, diagnostics.Sink{})
	if err := os.Symlink(other, leaf); err != nil {
		t.Fatal(err)
	}
	_, err := authority.SelectOperation(ctx, testSelectionSpec(t, 73), receivecontract.AutomaticOperation())
	if !errors.Is(err, ErrUnsafeNamespace) || !errors.Is(err, ErrDestinationChanged) {
		t.Fatalf("SelectOperation after leaf became symlink = %v, want ErrUnsafeNamespace + ErrDestinationChanged", err)
	}
	if diag, ok := DiagnosticFor(err); !ok || diag.Stage != FailureDestinationBinding || diag.DestinationBinding != DestinationBindingChanged {
		t.Fatalf("DiagnosticFor(%v) = (%+v, %t), want destination_binding/changed", err, diag, ok)
	}
	requireAbsent(t, filepath.Join(other, ControlDirName))

	midParent := filepath.Join(base, "mid")
	midLeaf := filepath.Join(midParent, "leaf")
	midSelectAuth := bindDeferredRoot(t, midLeaf, diagnostics.Sink{})
	midCreateAuth := bindDeferredRoot(t, midLeaf, diagnostics.Sink{})
	midLookup, err := midCreateAuth.SelectOperation(ctx, testSelectionSpec(t, 77), receivecontract.AutomaticOperation())
	if err != nil || midLookup.Kind() != LookupCreateReady {
		t.Fatalf("SelectOperation(midCreateAuth) = (%v, %v)", midLookup.Kind(), err)
	}
	if err := os.Symlink(other, midParent); err != nil {
		t.Fatal(err)
	}
	if _, err := midSelectAuth.SelectOperation(ctx, testSelectionSpec(t, 79), receivecontract.AutomaticOperation()); !errors.Is(err, ErrUnsafeNamespace) || !errors.Is(err, ErrDestinationChanged) {
		t.Fatalf("SelectOperation after intermediate segment became symlink = %v, want ErrUnsafeNamespace + ErrDestinationChanged", err)
	} else if diag, ok := DiagnosticFor(err); !ok || diag.Stage != FailureDestinationBinding || diag.DestinationBinding != DestinationBindingChanged {
		t.Fatalf("DiagnosticFor(%v) = (%+v, %t), want destination_binding/changed", err, diag, ok)
	}
	art, err := receivecontract.NewSingleFileDirectoryTree(testID16[catalog.FileID](80), "a.txt", "a.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := midCreateAuth.CreateOperation(ctx, midLookup, art); !errors.Is(err, ErrUnsafeNamespace) || !errors.Is(err, ErrDestinationChanged) {
		t.Fatalf("CreateOperation after intermediate segment became symlink = %v, want ErrUnsafeNamespace + ErrDestinationChanged", err)
	} else if diag, ok := DiagnosticFor(err); !ok || diag.Stage != FailureDestinationBinding || diag.DestinationBinding != DestinationBindingChanged {
		t.Fatalf("DiagnosticFor(%v) = (%+v, %t), want destination_binding/changed", err, diag, ok)
	}
	requireAbsent(t, filepath.Join(other, "leaf", ControlDirName))
}

func TestDeferredRootRejectsVanishedPreflightedAncestor(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("before select", func(t *testing.T) {
		t.Parallel()
		base := t.TempDir()
		ancestor := filepath.Join(base, "mounted")
		if err := os.Mkdir(ancestor, 0o755); err != nil {
			t.Fatal(err)
		}
		auth := bindDeferredRoot(t, filepath.Join(ancestor, "sub", "leaf"), diagnostics.Sink{})
		if err := os.Remove(ancestor); err != nil {
			t.Fatal(err)
		}
		_, err := auth.SelectOperation(ctx, testSelectionSpec(t, 81), receivecontract.AutomaticOperation())
		diag, ok := DiagnosticFor(err)
		if !ok || diag.Stage != FailureDestinationBinding || diag.DestinationBinding != DestinationBindingNotFound {
			t.Fatalf("SelectOperation after ancestor vanished = (%v, %+v, %t), want not_found", err, diag, ok)
		}
		requireAbsent(t, ancestor)
	})

	t.Run("before create", func(t *testing.T) {
		t.Parallel()
		base := t.TempDir()
		ancestor := filepath.Join(base, "mounted")
		if err := os.Mkdir(ancestor, 0o755); err != nil {
			t.Fatal(err)
		}
		auth := bindDeferredRoot(t, filepath.Join(ancestor, "sub", "leaf"), diagnostics.Sink{})
		lookup, err := auth.SelectOperation(ctx, testSelectionSpec(t, 83), receivecontract.AutomaticOperation())
		if err != nil || lookup.Kind() != LookupCreateReady {
			t.Fatalf("SelectOperation = (%v, %v)", lookup.Kind(), err)
		}
		if err := os.Remove(ancestor); err != nil {
			t.Fatal(err)
		}
		art, err := receivecontract.NewSingleFileDirectoryTree(testID16[catalog.FileID](84), "a.txt", "a.txt")
		if err != nil {
			t.Fatal(err)
		}
		_, err = auth.CreateOperation(ctx, lookup, art)
		diag, ok := DiagnosticFor(err)
		if !ok || diag.Stage != FailureDestinationBinding || diag.DestinationBinding != DestinationBindingNotFound {
			t.Fatalf("CreateOperation after ancestor vanished = (%v, %+v, %t), want not_found", err, diag, ok)
		}
		requireAbsent(t, ancestor)
	})
}

func TestDeferredRootRejectsReplacedPreflightedAncestor(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	replaceAncestor := func(t *testing.T, base, ancestor string) {
		t.Helper()
		// Keep the original directory alive under a sibling name so POSIX
		// filesystems cannot immediately recycle its inode into the new dir.
		displaced := filepath.Join(base, "displaced-original")
		if err := os.Rename(ancestor, displaced); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(ancestor, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("before select", func(t *testing.T) {
		t.Parallel()
		base := t.TempDir()
		ancestor := filepath.Join(base, "mounted")
		if err := os.Mkdir(ancestor, 0o755); err != nil {
			t.Fatal(err)
		}
		auth := bindDeferredRoot(t, filepath.Join(ancestor, "sub", "leaf"), diagnostics.Sink{})
		replaceAncestor(t, base, ancestor)

		_, err := auth.SelectOperation(ctx, testSelectionSpec(t, 93), receivecontract.AutomaticOperation())
		if !errors.Is(err, ErrUnsafeNamespace) || !errors.Is(err, ErrDestinationChanged) {
			t.Fatalf("SelectOperation after ancestor replaced = %v, want ErrUnsafeNamespace + ErrDestinationChanged", err)
		}
		diag, ok := DiagnosticFor(err)
		if !ok || diag.Stage != FailureDestinationBinding || diag.DestinationBinding != DestinationBindingChanged {
			t.Fatalf("DiagnosticFor(%v) = (%+v, %t), want destination_binding/changed", err, diag, ok)
		}
		requireAbsent(t, filepath.Join(ancestor, "sub"))
		requireAbsent(t, filepath.Join(ancestor, ControlDirName))
	})

	t.Run("before create", func(t *testing.T) {
		t.Parallel()
		base := t.TempDir()
		ancestor := filepath.Join(base, "mounted")
		if err := os.Mkdir(ancestor, 0o755); err != nil {
			t.Fatal(err)
		}
		auth := bindDeferredRoot(t, filepath.Join(ancestor, "sub", "leaf"), diagnostics.Sink{})
		lookup, err := auth.SelectOperation(ctx, testSelectionSpec(t, 95), receivecontract.AutomaticOperation())
		if err != nil || lookup.Kind() != LookupCreateReady {
			t.Fatalf("SelectOperation = (%v, %v)", lookup.Kind(), err)
		}
		replaceAncestor(t, base, ancestor)

		art, err := receivecontract.NewSingleFileDirectoryTree(testID16[catalog.FileID](96), "a.txt", "a.txt")
		if err != nil {
			t.Fatal(err)
		}
		_, err = auth.CreateOperation(ctx, lookup, art)
		if !errors.Is(err, ErrUnsafeNamespace) || !errors.Is(err, ErrDestinationChanged) {
			t.Fatalf("CreateOperation after ancestor replaced = %v, want ErrUnsafeNamespace + ErrDestinationChanged", err)
		}
		diag, ok := DiagnosticFor(err)
		if !ok || diag.Stage != FailureDestinationBinding || diag.DestinationBinding != DestinationBindingChanged {
			t.Fatalf("DiagnosticFor(%v) = (%+v, %t), want destination_binding/changed", err, diag, ok)
		}
		requireAbsent(t, filepath.Join(ancestor, "sub"))
		requireAbsent(t, filepath.Join(ancestor, ControlDirName))
	})
}

func TestDeferredRootRollsBackCreatedTreeOnCertificationFailure(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("unsupported filesystem cleans up freshly created tree", func(t *testing.T) {
		t.Parallel()
		base := t.TempDir()
		root := filepath.Join(base, "n", "a", "b")
		stream, err := diagnostics.NewStream(32, time.Now)
		if err != nil {
			t.Fatal(err)
		}
		auth := bindDeferredRoot(t, root, stream.Sink())
		auth.probeDest = func(*containerfs.Dir) (containerfs.Capabilities, error) {
			return containerfs.NewCapabilities(false, "unsafe-publication"), nil
		}
		_, err = createSingleFileOperation(t, auth, 85)
		diag, ok := DiagnosticFor(err)
		if !ok || diag.Stage != FailureDestinationBinding || diag.DestinationBinding != DestinationBindingUnsupportedFilesystem {
			t.Fatalf("CreateOperation err = (%v, %+v, %t), want unsupported_filesystem", err, diag, ok)
		}
		requireAbsent(t, filepath.Join(base, "n"))
		requireDirectory(t, base)
		requireCorrelatedDeferredRejection(t, stream, DestinationBindingUnsupportedFilesystem, "")
	})

	t.Run("rollback stops at ancestor that gained sibling content", func(t *testing.T) {
		t.Parallel()
		base := t.TempDir()
		root := filepath.Join(base, "n", "a", "b")
		sibling := filepath.Join(base, "n", "keep.txt")
		auth := bindDeferredRoot(t, root, diagnostics.Sink{})
		auth.probeDest = func(*containerfs.Dir) (containerfs.Capabilities, error) {
			if err := os.WriteFile(sibling, []byte("keep"), 0o600); err != nil {
				t.Fatal(err)
			}
			return containerfs.Capabilities{}, fs.ErrPermission
		}
		_, err := createSingleFileOperation(t, auth, 87)
		diag, ok := DiagnosticFor(err)
		if !ok || diag.Stage != FailureDestinationBinding || diag.DestinationBinding != DestinationBindingAccessDenied {
			t.Fatalf("CreateOperation err = (%v, %+v, %t), want access_denied", err, diag, ok)
		}
		requireAbsent(t, filepath.Join(base, "n", "a"))
		requireDirectory(t, filepath.Join(base, "n"))
		if data, readErr := os.ReadFile(sibling); readErr != nil || string(data) != "keep" {
			t.Fatalf("sibling content damaged: data=%q err=%v", data, readErr)
		}
	})

	t.Run("peer-created directory is preserved when certification fails", func(t *testing.T) {
		t.Parallel()
		base := t.TempDir()
		root := filepath.Join(base, "peer-created")
		auth := bindDeferredRoot(t, root, diagnostics.Sink{})
		lookup, err := auth.SelectOperation(ctx, testSelectionSpec(t, 89), receivecontract.AutomaticOperation())
		if err != nil || lookup.Kind() != LookupCreateReady {
			t.Fatalf("SelectOperation = (%v, %v)", lookup.Kind(), err)
		}
		if err := os.Mkdir(root, 0o755); err != nil {
			t.Fatal(err)
		}
		auth.probeDest = func(*containerfs.Dir) (containerfs.Capabilities, error) {
			return containerfs.Capabilities{}, fs.ErrPermission
		}
		art, err := receivecontract.NewSingleFileDirectoryTree(testID16[catalog.FileID](90), "a.txt", "a.txt")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := auth.CreateOperation(ctx, lookup, art); err == nil {
			t.Fatal("expected CreateOperation to fail when probe fails")
		}
		requireDirectory(t, root)
	})
}

func TestDeferredRootTraceDistinguishesPeerCreatedAdmissionFromMaterialization(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := filepath.Join(t.TempDir(), "shared", "dest")
	first := bindDeferredRoot(t, root, diagnostics.Sink{})

	stream, err := diagnostics.NewStream(32, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	second := bindDeferredRoot(t, root, stream.Sink())

	if _, err := createSingleFileOperation(t, first, 91); err != nil {
		t.Fatalf("first CreateOperation: %v", err)
	}
	lookup, err := second.SelectOperation(ctx, testSelectionSpec(t, 91), receivecontract.AutomaticOperation())
	if err != nil || lookup.Kind() != LookupAlreadyRunning {
		t.Fatalf("second SelectOperation = (%v, %v), want LookupAlreadyRunning", lookup.Kind(), err)
	}
	_ = stream.Close()

	var sawAdmitted, sawMaterialized bool
	for rec := range stream.Records() {
		if rec.Name() != "filesystem_output" || rec.Payload().Get("runtime_operation").Text() != "admit_destination" {
			continue
		}
		switch rec.Payload().Get("runtime_decision").Text() {
		case "admitted":
			sawAdmitted = true
		case "materialized":
			sawMaterialized = true
		}
	}
	if !sawAdmitted || sawMaterialized {
		t.Fatalf("peer-created bind trace: admitted=%t materialized=%t, want (true, false)", sawAdmitted, sawMaterialized)
	}
}

func TestDeferredRootRejectsOverlongPOSIXMissingSegmentBeforeMaterialize(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("Windows UTF-16 segment limit is covered by TestWindowsDeferredRootPreflightAndLongPaths")
	}
	base := t.TempDir()
	overlong := filepath.Join(base, "never", strings.Repeat("a", 256))
	auth, err := New(Config{RootPath: overlong, CreateRoot: true})
	if err != nil {
		t.Fatal(err)
	}
	defer auth.Close()
	bindErr := auth.PrepareDestination(context.Background())
	if !errors.Is(bindErr, ErrNameRejected) {
		t.Fatalf("PrepareDestination(overlong) = %v, want ErrNameRejected", bindErr)
	}
	if diag, ok := DiagnosticFor(bindErr); !ok || diag.Stage != FailureDestinationBinding || diag.DestinationBinding != DestinationBindingInvalidPath {
		t.Fatalf("DiagnosticFor(%v) = (%+v, %t), want destination_binding/invalid_path", bindErr, diag, ok)
	}
	requireAbsent(t, filepath.Join(base, "never"))
}

func TestDeferredRootAllowsPOSIXWriteExecuteOnlyAncestor(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX directory permission bits")
	}
	base := t.TempDir()
	dropbox := filepath.Join(base, "dropbox")
	if err := os.Mkdir(dropbox, 0o311); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dropbox, 0o755) })
	leaf := filepath.Join(dropbox, "dest")
	authority := bindDeferredRoot(t, leaf, diagnostics.Sink{})
	if _, err := createSingleFileOperation(t, authority, 75); err != nil {
		t.Fatalf("CreateOperation under mode 0311 ancestor: %v", err)
	}
	requireDirectory(t, filepath.Join(leaf, ControlDirName))
}

func replaceCreatedDirWithFile(t *testing.T, base, dirPath, content string) {
	t.Helper()
	displaced := filepath.Join(base, "displaced-"+filepath.Base(dirPath))
	if err := os.Rename(dirPath, displaced); err != nil {
		t.Fatalf("rename %q aside: %v", dirPath, err)
	}
	if err := os.WriteFile(dirPath, []byte(content), 0o600); err != nil {
		t.Fatalf("write replacement file %q: %v", dirPath, err)
	}
}

func requireRegularFileContent(t *testing.T, path, want string) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		t.Fatalf("%s: want regular file preserved, got info=%v err=%v", path, info, err)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != want {
		t.Fatalf("%s content = (%q, %v), want %q", path, got, err, want)
	}
}

func TestDeferredRollbackCertifyFailurePreservesRegularFileReplacement(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	root := filepath.Join(base, "n", "a")
	auth := bindDeferredRoot(t, root, diagnostics.Sink{})
	auth.probeDest = func(*containerfs.Dir) (containerfs.Capabilities, error) {
		replaceCreatedDirWithFile(t, base, root, "keep-cert")
		return containerfs.Capabilities{}, fs.ErrPermission
	}
	if _, err := createSingleFileOperation(t, auth, 97); err == nil {
		t.Fatal("expected CreateOperation to fail when certification fails")
	}
	requireRegularFileContent(t, root, "keep-cert")
	requireDirectory(t, filepath.Join(base, "n"))
}

func TestDeferredBindingRejectionStopsAuthority(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	assertStopped := func(t *testing.T, auth *Authority) {
		t.Helper()
		if auth.stage != stageStopped || auth.pending != nil || auth.admission != nil {
			t.Fatalf("authority state = (stage=%v pending=%v admission=%v), want (stageStopped, nil, nil)",
				auth.stage, auth.pending, auth.admission)
		}
	}

	t.Run("PrepareDestination rejection stops authority", func(t *testing.T) {
		t.Parallel()
		base := t.TempDir()
		blocker := filepath.Join(base, "file-parent")
		if err := os.WriteFile(blocker, []byte("file"), 0o600); err != nil {
			t.Fatal(err)
		}
		auth, err := New(Config{RootPath: filepath.Join(blocker, "leaf"), CreateRoot: true})
		if err != nil {
			t.Fatal(err)
		}
		defer auth.Close()
		if err := auth.PrepareDestination(ctx); err == nil {
			t.Fatal("expected PrepareDestination to reject file ancestor")
		}
		assertStopped(t, auth)
		if retryErr := auth.PrepareDestination(ctx); !errors.Is(retryErr, transfer.ErrInvalidOutputBinding) {
			t.Fatalf("repeat PrepareDestination = %v, want ErrInvalidOutputBinding", retryErr)
		}
		if _, selectErr := auth.SelectOperation(ctx, testSelectionSpec(t, 100), receivecontract.AutomaticOperation()); !errors.Is(selectErr, transfer.ErrInvalidOutputBinding) {
			t.Fatalf("SelectOperation after rejected PrepareDestination = %v, want ErrInvalidOutputBinding", selectErr)
		}
	})

	t.Run("SelectOperation probe failure stops authority", func(t *testing.T) {
		t.Parallel()
		base := t.TempDir()
		leaf := filepath.Join(base, "n", "a")
		auth := bindDeferredRoot(t, leaf, diagnostics.Sink{})
		if err := os.WriteFile(filepath.Join(base, "n"), []byte("file"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := auth.SelectOperation(ctx, testSelectionSpec(t, 101), receivecontract.AutomaticOperation()); err == nil {
			t.Fatal("expected SelectOperation to reject replaced parent")
		}
		assertStopped(t, auth)
		if _, retryErr := auth.SelectOperation(ctx, testSelectionSpec(t, 101), receivecontract.AutomaticOperation()); !errors.Is(retryErr, transfer.ErrInvalidOutputBinding) {
			t.Fatalf("repeat SelectOperation = %v, want ErrInvalidOutputBinding", retryErr)
		}
	})

	t.Run("SelectOperation certification failure stops authority", func(t *testing.T) {
		t.Parallel()
		base := t.TempDir()
		leaf := filepath.Join(base, "peer-dir")
		auth := bindDeferredRoot(t, leaf, diagnostics.Sink{})
		if err := os.Mkdir(leaf, 0o755); err != nil {
			t.Fatal(err)
		}
		auth.probeDest = func(*containerfs.Dir) (containerfs.Capabilities, error) {
			return containerfs.Capabilities{}, fs.ErrPermission
		}
		if _, err := auth.SelectOperation(ctx, testSelectionSpec(t, 103), receivecontract.AutomaticOperation()); err == nil {
			t.Fatal("expected SelectOperation to reject failing certification")
		}
		assertStopped(t, auth)
		if _, retryErr := auth.SelectOperation(ctx, testSelectionSpec(t, 103), receivecontract.AutomaticOperation()); !errors.Is(retryErr, transfer.ErrInvalidOutputBinding) {
			t.Fatalf("repeat SelectOperation = %v, want ErrInvalidOutputBinding", retryErr)
		}
	})

	t.Run("CreateOperation materialize failure stops authority", func(t *testing.T) {
		t.Parallel()
		base := t.TempDir()
		leaf := filepath.Join(base, "n", "a")
		auth := bindDeferredRoot(t, leaf, diagnostics.Sink{})
		lookup, err := auth.SelectOperation(ctx, testSelectionSpec(t, 105), receivecontract.AutomaticOperation())
		if err != nil || lookup.Kind() != LookupCreateReady {
			t.Fatalf("SelectOperation = (%v, %v)", lookup.Kind(), err)
		}
		if err := os.WriteFile(filepath.Join(base, "n"), []byte("file"), 0o600); err != nil {
			t.Fatal(err)
		}
		art, err := receivecontract.NewSingleFileDirectoryTree(testID16[catalog.FileID](106), "a.txt", "a.txt")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := auth.CreateOperation(ctx, lookup, art); err == nil {
			t.Fatal("expected CreateOperation to reject replaced parent")
		}
		assertStopped(t, auth)
		if _, retryErr := auth.CreateOperation(ctx, lookup, art); !errors.Is(retryErr, transfer.ErrInvalidOutputBinding) {
			t.Fatalf("repeat CreateOperation = %v, want ErrInvalidOutputBinding", retryErr)
		}
		if _, selectErr := auth.SelectOperation(ctx, testSelectionSpec(t, 105), receivecontract.AutomaticOperation()); !errors.Is(selectErr, transfer.ErrInvalidOutputBinding) {
			t.Fatalf("SelectOperation after rejected CreateOperation = %v, want ErrInvalidOutputBinding", selectErr)
		}
	})

	t.Run("CreateOperation certification failure stops authority", func(t *testing.T) {
		t.Parallel()
		base := t.TempDir()
		leaf := filepath.Join(base, "n", "a")
		auth := bindDeferredRoot(t, leaf, diagnostics.Sink{})
		lookup, err := auth.SelectOperation(ctx, testSelectionSpec(t, 107), receivecontract.AutomaticOperation())
		if err != nil || lookup.Kind() != LookupCreateReady {
			t.Fatalf("SelectOperation = (%v, %v)", lookup.Kind(), err)
		}
		auth.probeDest = func(*containerfs.Dir) (containerfs.Capabilities, error) {
			return containerfs.Capabilities{}, fs.ErrPermission
		}
		art, err := receivecontract.NewSingleFileDirectoryTree(testID16[catalog.FileID](108), "a.txt", "a.txt")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := auth.CreateOperation(ctx, lookup, art); err == nil {
			t.Fatal("expected CreateOperation to fail when certification fails")
		}
		assertStopped(t, auth)
		requireAbsent(t, filepath.Join(base, "n"))
		if _, retryErr := auth.CreateOperation(ctx, lookup, art); !errors.Is(retryErr, transfer.ErrInvalidOutputBinding) {
			t.Fatalf("repeat CreateOperation = %v, want ErrInvalidOutputBinding", retryErr)
		}
	})
}
