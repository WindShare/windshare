package account

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/serviceauthority"
)

func TestLoginSwitchCommitsLocallyWithoutReassigningShares(t *testing.T) {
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
	pending := now.PendingLogin
	if pending.Context != LoginShareReady || pending.ExpiresAt != second.ExpiresAt {
		t.Fatalf("unexpected recovery context: %+v", pending)
	}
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
	retryErr := s.CompleteLogin(WithOperationID(ctx, "retry"), pending.ID)
	after, _ := s.Snapshot()
	if ResolveCommandFailure(retryErr, after).Recovery != FinishLogin || after.PendingLogin != pending || after.Account != before.Account {
		t.Fatal("retry discarded pending login")
	}
	store.full = false
	if err := s.CompleteLogin(WithOperationID(ctx, "finish"), pending.ID); err != nil {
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
	var reasons []string
	var commits, completions []string
	for _, event := range drainDiagnostics(stream) {
		requirePrivateDiagnostics(t, event, "fixture-password", second.Secret, second.Ticket, first.Secret)
		p := event.Payload()
		if p.Get("action").Text() == string(CommandCompleteLogin) {
			if p.Get("origin_operation_id").Text() != "login-1" {
				t.Fatalf("lost originating login on %s", event.Name())
			}
			switch event.Name() {
			case "account_local_commit":
				commits = append(commits, p.Get("operation_id").Text())
			case "account_command_completed":
				completions = append(completions, p.Get("operation_id").Text())
			}
		}
		if event.Name() == "account_login_switch_changed" {
			if event.Payload().Get("operation_id").Text() != "login-1" {
				t.Fatal("lost the originating login during local recovery")
			}
			reasons = append(reasons, event.Payload().Get("reason").Text())
		}
	}
	if !slices.Equal(commits, []string{"retry", "finish"}) || !slices.Equal(completions, commits) {
		t.Fatalf("recovery attempts lost their own identity: commits=%v completions=%v", commits, completions)
	}
	if len(reasons) != 2 || reasons[0] != "pending_save" || reasons[1] != "completed" {
		t.Fatalf("login lifecycle: %v", reasons)
	}
}

func TestCancelDiagnosticsOnlyLinkMatchingLogin(t *testing.T) {
	cfg, issued := accountFixture(t)
	stream, err := diagnostics.NewStream(16, nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Diagnostics = stream.Sink()
	s := testService(t, cfg)
	ctx := t.Context()
	id := s.retainLogin(WithOperationID(ctx, "original"), Record{}, "alice", issued)
	if err := s.CancelLogin(WithOperationID(ctx, "stale"), "other"); !errors.Is(err, ErrSuperseded) {
		t.Fatal("accepted stale cancel")
	}
	if err := s.CancelLogin(WithOperationID(ctx, "cancel"), id); err != nil {
		t.Fatal(err)
	}
	s.Close()
	var seen int
	for _, event := range drainDiagnostics(stream) {
		requirePrivateDiagnostics(t, event, issued.Secret, issued.Ticket, "alice", id)
		if event.Name() == "account_command_completed" {
			p := event.Payload()
			if (p.Get("operation_id").Text() == "cancel") != (p.Get("origin_operation_id").Text() == "original") {
				t.Fatal("origin must match the cancelled login")
			}
			seen++
		}
	}
	if seen != 2 {
		t.Fatalf("expected both cancel attempts, got %d", seen)
	}
}

func TestPendingLoginSurvivesSetupBeforeFirstCredential(t *testing.T) {
	for _, mode := range []string{"official share", "another process"} {
		t.Run(mode, func(t *testing.T) {
			cfg, issued := accountFixture(t)
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				store := &toggleWriteStore{Store: &MemoryStore{}, full: true}
				cfg.Store = store
				var requests int
				cfg.Client = clientFunc(func(r *http.Request) (*http.Response, error) {
					requests++
					if r.URL.Path != "/v1/accounts" {
						t.Errorf("unexpected request: %s", r.URL.Path)
					}
					prompt := Challenge{Mode: emailChallenge, ExpiresAt: uint64(cfg.Now().Unix()) + 120}
					return accountReply(t, http.StatusPreconditionRequired, fault{Kind: "verification", Challenge: prompt}), nil
				})
				s := testService(t, cfg)
				err := s.commitLogin(ctx, Record{}, "alice", issued)
				before, _ := s.Snapshot()
				if before.PendingLogin.ID == "" || ResolveCommandFailure(err, before).Recovery != FinishLogin {
					t.Fatalf("missing local recovery: %v", err)
				}
				store.full = false
				wantRequests := 0
				if mode == "official share" {
					share := s.NewShareAuthorization(ctx)
					share.beginOfficialUse()
					source := &Source{share: share, address: "primary"}
					synctest.Wait()
					wantRequests = 1
					waiting, _ := s.Snapshot()
					if waiting.State != EmailRequired || waiting.PendingLogin != before.PendingLogin ||
						waiting.Account != "" || source.ReserveRegistrationAuthorization().Bearer != "" {
						t.Fatal("registration cancelled or activated the pending login")
					}
					share.Close()
					synctest.Wait()
				} else {
					// The transaction can observe setup before a reload does.
					if _, err := testService(t, cfg).initialize(ctx); err != nil {
						t.Fatal(err)
					}
				}
				if err := s.CompleteLogin(ctx, before.PendingLogin.ID); err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				after, _ := s.Snapshot()
				saved, err := store.Load(ctx)
				if err != nil || saved.SetupSecret != "" || saved.Proof != nil || saved.Credential == nil || saved.Credential.ID != issued.Credential ||
					after.PendingLogin.ID != "" || after.State != Ready || requests != wantRequests {
					t.Fatalf("local completion: state=%s requests=%d err=%v", after.State, requests, err)
				}
			})
		})
	}
}

func TestPendingLoginContextUsesCurrentSelectionAndAllowance(t *testing.T) {
	cfg, first := accountFixture(t)
	second := otherAccount(t, cfg, first)
	cfg.Store = &MemoryStore{record: cachedRecord(first)}
	s := testService(t, cfg)
	current, _ := s.Snapshot()
	current.Username = "alice"
	// The username can change while an issued credential waits to be saved.
	// Only the account ID distinguishes a new device from a different account.
	if current.loginContext(first.Account) != LoginSameAccount {
		t.Fatal("a different device for the same account was treated as a switch")
	}
	for _, tc := range []struct {
		state     State
		allowance serviceauthority.Allowance
		want      LoginContext
	}{
		{Ready, serviceauthority.AllowanceAvailable, LoginShareReady},
		{Ready, serviceauthority.AllowancePrioritySpent, LoginShareReady},
		{Ready, serviceauthority.AllowanceSpent, LoginSelectedOnly},
		{Ready, serviceauthority.AllowanceStale, LoginSelectedOnly},
		{RefreshRequired, serviceauthority.AllowanceAvailable, LoginSelectedOnly},
		{Unavailable, serviceauthority.AllowanceAvailable, LoginSelectedOnly},
		{Denied, serviceauthority.AllowanceAvailable, LoginSelectedOnly},
		{StorageError, serviceauthority.AllowanceAvailable, LoginSelectionUnknown},
	} {
		current.State, current.Allowance = tc.state, tc.allowance
		if tc.state == StorageError {
			current.Selection = SelectionUnknown
		}
		if got := current.loginContext(second.Account); got != tc.want {
			t.Errorf("state=%s allowance=%s: got %s, want %s", tc.state, tc.allowance, got, tc.want)
		}
	}
	if (Snapshot{State: Pending, Selection: SignedOut}).loginContext(second.Account) != LoginSignedOut {
		t.Fatal("first sign-in reported an existing account")
	}
}

func TestPendingLoginDoesNotPromiseSharingAfterCommitReadFailure(t *testing.T) {
	cfg, first := accountFixture(t)
	second := otherAccount(t, cfg, first)
	store := &interruptedSelectionStore{}
	store.record = cachedRecord(first)
	cfg.Store = store
	s := testService(t, cfg)
	ctx := t.Context()
	before, _ := s.Snapshot()
	store.setError(ErrUnreadableState)
	err := s.commitLogin(ctx, cachedRecord(first), "alice", second)
	failed, _ := s.Snapshot()
	if !errors.Is(err, ErrUnreadableState) || failed.PendingLogin.Context != LoginSelectionUnknown || failed.State != StorageError {
		t.Fatalf("could not confirm selection: state=%s pending=%+v err=%v", failed.State, failed.PendingLogin, err)
	}
	store.setError(nil)
	if err := s.ReloadSelection(ctx); err != nil {
		t.Fatal(err)
	}
	reloaded, _ := s.Snapshot()
	if reloaded.Account != before.Account || reloaded.PendingLogin.ID != failed.PendingLogin.ID || reloaded.PendingLogin.Context != LoginShareReady {
		t.Fatalf("selection did not recover with the original login: %+v", reloaded.PendingLogin)
	}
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
			s.retainLogin(t.Context(), start, "alice", second)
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
				if err := s.commitLogin(ctx, start, "bob", first); err != nil {
					t.Fatal(err)
				}
			}
			if err := s.CompleteLogin(ctx, id); !errors.Is(err, ErrSuperseded) {
				t.Fatalf("obsolete commit: %v", err)
			}
			after, _ := s.Snapshot()
			if after.PendingLogin.ID != "" {
				t.Fatal("obsolete login is still pending")
			}
			if reason == "replaced" && after.selectionKey() != cachedRecord(first).selectionKey() {
				t.Fatal("stale completion displaced the saved replacement")
			}
			if stored, err := store.Load(ctx); err != nil || stored.Credential != nil && stored.Credential.ID == second.Credential {
				t.Fatal("stale credential installed")
			}
		})
	}
}
