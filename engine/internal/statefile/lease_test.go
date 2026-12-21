package statefile

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestLeaseLifecycle(t *testing.T) {
	settings := filepath.Join(t.TempDir(), "settings.json")
	const name = "credential"
	check := func() error {
		return Transact(t.Context(), settings, func(tx *Transaction) error { return tx.CheckLease(name) })
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	err := WithLease(ctx, settings, name, func() error {
		if err := check(); !errors.Is(err, ErrLeased) {
			t.Fatalf("active lease: %v", err)
		}
		err := WithLease(ctx, settings, name, func() error { t.Fatal("duplicate owner"); return nil })
		if !errors.Is(err, ErrLeased) {
			t.Fatalf("duplicate lease: %v", err)
		}
		// Simulate a process losing its lock without unlinking the file.
		cancel()
		return ctx.Err()
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := check(); err != nil {
		t.Fatal("stale lease blocked next transaction", err)
	}
	path, err := leasePath(settings, name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("stale lease not removed", err)
	}
	if err := WithLease(t.Context(), settings, "../settings.json", func() error { return nil }); !errors.Is(err, os.ErrInvalid) {
		t.Fatal("invalid lease name accepted", err)
	}
}
