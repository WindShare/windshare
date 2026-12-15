package statefile

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestPublicationSeparatesReplacementFromDirectorySync(t *testing.T) {
	failure := errors.New("injected I/O error")
	for _, tc := range []struct {
		name                string
		replaceErr, syncErr error
		outcome             Publication
	}{
		{"denied", os.ErrPermission, nil, NotReplaced},
		{"lost acknowledgement", failure, nil, ReplacementUnknown},
		{"parent sync", nil, failure, DurabilityUncertain},
		{"published", nil, nil, Replaced},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "selection")
			if err := Write(t.Context(), path, []byte("before")); err != nil {
				t.Fatal(err)
			}
			replace := func(ctx context.Context, source, destination string) error {
				if tc.replaceErr != nil {
					return tc.replaceErr
				}
				return replaceFile(ctx, source, destination)
			}
			synced := false
			syncParent := func(destination string) error {
				synced = true
				if destination != path {
					t.Fatal("synced the wrong directory")
				}
				return tc.syncErr
			}
			outcome, err := publish(t.Context(), path, []byte("after"), replace, syncParent)
			wantErr := tc.replaceErr
			if wantErr == nil {
				wantErr = tc.syncErr
			}
			if outcome != tc.outcome || !errors.Is(err, wantErr) {
				t.Fatalf("publication=%s err=%v", outcome, err)
			}
			want := "before"
			if tc.replaceErr == nil {
				want = "after"
			}
			if data, err := os.ReadFile(path); err != nil || string(data) != want || synced != (tc.replaceErr == nil) {
				t.Fatalf("content=%q synced=%t err=%v", data, synced, err)
			}
			if entries, err := os.ReadDir(filepath.Dir(path)); err != nil || len(entries) != 1 {
				t.Fatal("staging file left behind")
			}
		})
	}
}
