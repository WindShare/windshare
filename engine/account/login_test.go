package account

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"
)

func TestLoginSwitchCommitsLocallyWithoutReassigningShares(t *testing.T) {
	cfg, first := accountFixture(t)
	second := otherAccount(t, cfg, first)
	second.Username = "alice"
	store := &toggleWriteStore{Store: &MemoryStore{record: cachedRecord(first)}, full: true}
	cfg.Store = store
	calls := 0
	cfg.Client = clientFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/v1/accounts/login" {
			t.Fatalf("unexpected request %s", r.URL.Path)
		}
		calls++
		return accountReply(t, http.StatusOK, second), nil
	})
	s := testService(t, cfg)
	ctx := t.Context()
	before, _ := s.Snapshot()
	loginErr := s.Login(ctx, "alice", "fixture-password")
	now, _ := s.Snapshot()
	pending := now.PendingLogin
	receipt := ResolveCommandFailure(loginErr, now)
	if pending.ID == "" || pending.Username != "alice" || now.Account != before.Account || receipt.Recovery != FinishLogin || receipt.Effect != AwaitingSave || receipt.Storage.Kind != StorageFull {
		t.Fatalf("selection changed or missing recovery: %+v", receipt)
	}
	replaced := now
	replaced.PendingLogin.ID = "another"
	if ResolveCommandFailure(loginErr, replaced).Recovery != CheckAccount {
		t.Fatal("attached a later login to an earlier failure")
	}
	wire, err := json.Marshal(now)
	if err != nil || bytes.Contains(wire, []byte(second.Secret)) || bytes.Contains(wire, []byte("fixture-password")) || bytes.Contains(wire, []byte(second.Ticket)) {
		t.Fatal("private login material reached snapshot")
	}
	share := s.NewShareAuthorization(ctx)
	defer share.Close()
	requireBearer(t, &Source{share: share, address: "primary"}, first.Ticket)
	retryErr := s.CompleteLogin(ctx, pending.ID)
	after, _ := s.Snapshot()
	if ResolveCommandFailure(retryErr, after).Recovery != FinishLogin || after.PendingLogin != pending || after.Account != before.Account {
		t.Fatal("retry discarded pending login")
	}
	store.full = false
	if err := s.CompleteLogin(ctx, pending.ID); err != nil {
		t.Fatal(err)
	}
	after, _ = s.Snapshot()
	if after.PendingLogin.ID != "" || after.Account == before.Account || calls != 1 {
		t.Fatalf("unexpected login commit: calls=%d", calls)
	}
	requireBearer(t, &Source{share: share, address: "backup"}, first.Ticket)
	next := s.NewShareAuthorization(ctx)
	defer next.Close()
	requireBearer(t, &Source{share: next, address: "primary"}, second.Ticket)
}

func TestPendingLoginEndsWithItsSelectionOrLifetime(t *testing.T) {
	for _, reason := range []string{"cancel", "exit", "expiry", "external switch", "device changed", "replaced"} {
		t.Run(reason, func(t *testing.T) {
			cfg, first := accountFixture(t)
			now := cfg.Now()
			cfg.Now = func() time.Time { return now }
			second := otherAccount(t, cfg, first)
			start := Record{}
			if reason == "device changed" {
				start = cachedRecord(first)
			}
			store := &MemoryStore{record: start}
			cfg.Store = store
			s := testService(t, cfg)
			ctx := t.Context()
			s.retainLogin(start, LoginSwitch{ID: "second", Username: "alice"}, second)
			snap, _ := s.Snapshot()
			id := snap.PendingLogin.ID
			if id == "" || (start.Credential == nil && snap.Account != "") {
				t.Fatal("staged login became active")
			}
			if err := s.CancelLogin(ctx, "stale"); !errors.Is(err, ErrSuperseded) {
				t.Fatal("stale cancel accepted")
			}
			switch reason {
			case "cancel":
				if err := s.CancelLogin(ctx, id); err != nil {
					t.Fatal(err)
				}
			case "exit":
				s.Close()
			case "expiry":
				now = time.Unix(int64(second.ExpiresAt), 0)
			case "external switch", "device changed":
				selected := cachedRecord(first)
				if reason == "device changed" {
					selected.Credential.ID[0] ^= 1
					selected.Ticket = ""
				}
				if _, err := store.Update(ctx, func(Record) (Record, error) { return selected, nil }); err != nil {
					t.Fatal(err)
				}
			case "replaced":
				s.mu.Lock()
				s.discardLoginLocked("replaced")
				s.mu.Unlock()
				s.retainLogin(start, LoginSwitch{ID: "first", Username: "bob"}, first)
			}
			if err := s.CompleteLogin(ctx, id); !errors.Is(err, ErrSuperseded) {
				t.Fatalf("obsolete commit: %v", err)
			}
			after, _ := s.Snapshot()
			if after.PendingLogin.ID == id || reason == "replaced" && after.PendingLogin.Username != "bob" {
				t.Fatal("stale result or lost replacement")
			}
			if stored, err := store.Load(ctx); err != nil || stored.Credential != nil && stored.Credential.ID == second.Credential {
				t.Fatal("stale credential installed")
			}
		})
	}
}
