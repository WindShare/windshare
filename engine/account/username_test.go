package account

import (
	"errors"
	"net/http"
	"syscall"
	"testing"
)

func TestConfirmedRenameSurvivesReloadUntilSessionRefresh(t *testing.T) {
	cfg, issued := accountFixture(t)
	ctx := t.Context()
	original := cachedRecord(issued)
	original.Credential.Username = "old-name"
	disk := &interruptedSelectionStore{}
	disk.record = original
	store := &toggleWriteStore{Store: disk, full: true}
	cfg.Store = store
	issued.Username = "new-name"
	requests := 0
	cfg.Client = clientFunc(func(*http.Request) (*http.Response, error) {
		requests++
		return accountReply(t, http.StatusOK, issued), nil
	})
	s := testService(t, cfg)
	before, changed := s.Snapshot()
	err := s.SetPassword(ctx, before.Account, " New-Name ", "test-password")
	current, _ := s.Snapshot()
	receipt := ResolveCommandFailure(err, current)
	if !errors.Is(err, syscall.ENOSPC) || receipt.Effect != ChangeApplied || receipt.Storage.Kind != StorageFull || receipt.Recovery != "" {
		t.Fatalf("rename receipt: %+v", receipt)
	}
	if current.Username != issued.Username || current.Account != before.Account || current.Credential != before.Credential || current.State != Ready {
		t.Fatalf("confirmed rename lost or selection changed: username=%q state=%s", current.Username, current.State)
	}
	select {
	case <-changed:
	default:
		t.Fatal("rename did not notify observers")
	}
	share := s.NewShareAuthorization(ctx)
	defer share.Close()
	requireBearer(t, &Source{share: share, address: "primary"}, original.Ticket)
	if restarted, _ := testService(t, cfg).Snapshot(); restarted.Username != original.Credential.Username || requests != 1 {
		t.Fatalf("unsaved rename reached disk or repeated: username=%q requests=%d", restarted.Username, requests)
	}

	disk.setError(ErrUnreadableState)
	if err := s.ReloadSelection(ctx); !errors.Is(err, ErrUnreadableState) {
		t.Fatal(err)
	}
	if unknown, _ := s.Snapshot(); unknown.Selection != SelectionUnknown || unknown.Username != "" {
		t.Fatal("an unknown selection exposed the previous username")
	}
	disk.setError(nil)
	// A different process can persist an unrelated edit with the old username.
	if _, err := disk.Update(ctx, func(r Record) (Record, error) {
		r.Profile = Profile{Revision: 1, Nickname: Nickname{Value: "Alice"}}
		return r, nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.ReloadSelection(ctx); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Snapshot(); got.Username != issued.Username || got.Profile.Nickname.Value != "Alice" {
		t.Fatalf("lost independent account changes: username=%q nickname=%q", got.Username, got.Profile.Nickname.Value)
	}

	// Another device can intentionally change the name back. Only an actual
	// session refresh can distinguish that from re-reading the original cache.
	issued.Username = original.Credential.Username
	store.full = false
	if _, err := s.RefreshOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Snapshot(); got.Username != issued.Username || requests != 2 {
		t.Fatalf("refresh did not supersede the rename: username=%q requests=%d", got.Username, requests)
	}
}

func TestConfirmedUsernameCannotOverrideAnotherStoredLogin(t *testing.T) {
	cfg, issued := accountFixture(t)
	ctx := t.Context()
	base := cachedRecord(issued)
	base.Credential.Username = "old-name"
	for _, tc := range []struct {
		name   string
		change func(*Credential)
	}{
		{"rename in another process", func(c *Credential) { c.Username = "other-name" }},
		{"new device for same account", func(c *Credential) { c.ID[0] ^= 1 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &MemoryStore{record: base}
			cfg.Store = store
			s := testService(t, cfg)
			check := func(want string) {
				t.Helper()
				if got, _ := s.Snapshot(); got.Username != want {
					t.Fatalf("username=%q, want %q", got.Username, want)
				}
			}
			s.retainConfirmedUsername(ctx, base, "new-name")
			check("new-name")
			replacement, err := store.Update(ctx, func(r Record) (Record, error) {
				tc.change(r.Credential)
				return r, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := s.ReloadSelection(ctx); err != nil {
				t.Fatal(err)
			}
			// A completion can arrive on either side of the reload.
			check(replacement.Credential.Username)
			s.retainConfirmedUsername(ctx, base, "new-name")
			check(replacement.Credential.Username)
		})
	}
}

func TestPasswordEditRequiresMatchingUsername(t *testing.T) {
	cfg, issued := accountFixture(t)
	cfg.Store = &MemoryStore{record: cachedRecord(issued)}
	issued.Username = "different-name"
	cfg.Client = clientFunc(func(*http.Request) (*http.Response, error) {
		return accountReply(t, http.StatusOK, issued), nil
	})
	s := testService(t, cfg)
	before, _ := s.Snapshot()
	err := s.SetPassword(t.Context(), before.Account, "new-name", "test-password")
	after, _ := s.Snapshot()
	if remoteOutcome(err) != Unconfirmed || !before.Equal(after) {
		t.Fatalf("mismatched reply was accepted: outcome=%s username=%q", remoteOutcome(err), after.Username)
	}
}
