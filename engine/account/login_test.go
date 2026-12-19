package account

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"testing/synctest"

	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/serviceauthority"
)

func TestUnsavedLoginKeepsCurrentAccountUntilReSignIn(t *testing.T) {
	cfg, first := accountFixture(t)
	second := otherAccount(t, cfg, first)
	second.Username = "alice"
	stream, err := diagnostics.NewStream(64, nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Diagnostics = stream.Sink()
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
	loginErr := s.Login(WithOperationID(ctx, "login-1"), "alice", "fixture-password")
	now, _ := s.Snapshot()
	receipt := ResolveCommandFailure(loginErr, now)
	if now.Account != before.Account || now.State != Ready || receipt.Recovery != SignInAgain || receipt.Effect != LoginNotSaved || receipt.Storage.Kind != StorageFull || receipt.Attempt != (Attempt{CommandLogin, Confirmed}) {
		t.Fatalf("unexpected unsaved login result: snap=%+v receipt=%+v", now, receipt)
	}
	wire, err := json.Marshal(now)
	if err != nil || bytes.Contains(wire, []byte(second.Secret)) || bytes.Contains(wire, []byte("fixture-password")) || bytes.Contains(wire, []byte(second.Ticket)) {
		t.Fatal("private login material reached snapshot")
	}
	share := s.NewShareAuthorization(ctx)
	defer share.Close()
	requireBearer(t, &Source{share: share, address: "primary"}, first.Ticket)

	// Once storage recovers, signing in again switches future shares while
	// keeping existing shares bound to the original account.
	store.full = false
	if err := s.Login(WithOperationID(ctx, "login-2"), "alice", "fixture-password"); err != nil {
		t.Fatal(err)
	}
	after, _ := s.Snapshot()
	if after.Account == before.Account || after.State != Ready || calls != 2 {
		t.Fatalf("unexpected re-sign-in commit: state=%s calls=%d", after.State, calls)
	}
	if retired := receipt.FollowUp(after); !retired.SelectionChanged || retired.Recovery != CheckAccount {
		t.Fatalf("old login receipt did not retire after switching: %+v", retired)
	}
	requireBearer(t, &Source{share: share, address: "backup"}, first.Ticket)
	next := s.NewShareAuthorization(ctx)
	defer next.Close()
	requireBearer(t, &Source{share: next, address: "primary"}, second.Ticket)
	for _, event := range drainDiagnostics(stream) {
		requirePrivateDiagnostics(t, event, "fixture-password", second.Secret, second.Ticket, first.Secret)
	}
}

func TestUnsavedLoginFromSignedOutStaysSignedOutAndAllowsSetup(t *testing.T) {
	cfg, issued := accountFixture(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		store := &toggleWriteStore{Store: &MemoryStore{}, full: true}
		cfg.Store = store
		cfg.Client = clientFunc(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case "/v1/accounts/login":
				return accountReply(t, http.StatusOK, issued), nil
			case "/v1/accounts":
				prompt := Challenge{Mode: emailChallenge, ExpiresAt: uint64(cfg.Now().Unix()) + 120}
				return accountReply(t, http.StatusPreconditionRequired, fault{Kind: "verification", Challenge: prompt}), nil
			default:
				t.Errorf("unexpected request: %s", r.URL.Path)
				return nil, errors.New("unexpected")
			}
		})
		s := testService(t, cfg)
		err := s.Login(ctx, "alice", "fixture-password")
		before, _ := s.Snapshot()
		receipt := ResolveCommandFailure(err, before)
		if before.Selection != SignedOut || before.Account != "" || receipt.Recovery != SignInAgain || receipt.Effect != LoginNotSaved {
			t.Fatalf("signed-out unsaved login mutated selection: snap=%+v receipt=%+v", before, receipt)
		}
		store.full = false
		share := s.NewShareAuthorization(ctx)
		share.beginOfficialUse()
		source := &Source{share: share, address: "primary"}
		synctest.Wait()
		waiting, _ := s.Snapshot()
		if waiting.State != EmailRequired || waiting.Selection != SignedOut || source.ReserveRegistrationAuthorization().Bearer != "" {
			t.Fatal("unsaved login blocked or authorized subsequent setup")
		}
		share.Close()
		synctest.Wait()
		if err := s.Login(ctx, "alice", "fixture-password"); err != nil {
			t.Fatal(err)
		}
		after, _ := s.Snapshot()
		saved, err := store.Load(ctx)
		if err != nil || saved.SetupSecret != "" || saved.Registration != nil || saved.Credential == nil || saved.Credential.ID != issued.Credential || after.State != Ready {
			t.Fatalf("re-sign-in after concurrent setup failed: state=%s err=%v", after.State, err)
		}
	})
}

func TestUnsavedLoginDoesNotPromiseSharingAfterCommitReadFailure(t *testing.T) {
	cfg, first := accountFixture(t)
	second := otherAccount(t, cfg, first)
	store := &interruptedSelectionStore{}
	store.record = cachedRecord(first)
	cfg.Store = store
	s := testService(t, cfg)
	ctx := t.Context()
	before, _ := s.Snapshot()
	store.setError(ErrUnreadableState)
	err := CommandLogin.bindFailure(cachedRecord(first), s.install(ctx, cachedRecord(first), second, sessionLogin))
	failed, _ := s.Snapshot()
	receipt := ResolveCommandFailure(err, failed)
	if !errors.Is(err, ErrUnreadableState) || failed.Selection != SelectionUnknown || failed.State != StorageError ||
		receipt.Recovery != CheckAccount || receipt.Effect != LoginNotSaved {
		t.Fatalf("could not confirm selection: state=%s receipt=%+v err=%v", failed.State, receipt, err)
	}
	store.setError(nil)
	if err := s.ReloadSelection(ctx); err != nil {
		t.Fatal(err)
	}
	reloaded, _ := s.Snapshot()
	if reloaded.Account != before.Account || reloaded.State != Ready || reloaded.Allowance != serviceauthority.AllowanceAvailable {
		t.Fatalf("selection did not recover to original account: %+v", reloaded)
	}
	if followed := receipt.FollowUp(reloaded); followed.SelectionChanged || followed.Recovery != SignInAgain || followed.Effect != LoginNotSaved {
		t.Fatalf("receipt retired on original account: %+v", followed)
	}
}
