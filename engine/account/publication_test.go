package account

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/serviceauthority"
	"github.com/windshare/windshare/engine/internal/statefile"
)

// Inject only the publication boundary. The file, writer lock, readback and
// account selection are shared with the production path.
type publicationStore struct {
	FileStore
	publish       publishRecord
	reads, writes int
	readErr       error
}

func (s *publicationStore) Load(ctx context.Context) (Record, error) {
	s.reads++
	if s.readErr != nil {
		return Record{}, s.readErr
	}
	return s.FileStore.Load(ctx)
}

func (s *publicationStore) Update(ctx context.Context, apply func(Record) (Record, error)) (Record, error) {
	return s.FileStore.update(ctx, apply, s.Load, func(ctx context.Context, path string, data []byte) (statefile.Publication, error) {
		s.writes++
		return s.publish(ctx, path, data)
	})
}

// A normal mutation may read the selection and recheck it under the writer
// lock. Count actual publications, since a no-op update writes nothing.
func (s *publicationStore) requireIO(t *testing.T, operation string, maxReads, writes int) {
	t.Helper()
	if s.reads > maxReads || s.writes != writes {
		t.Fatalf("%s: reads=%d writes=%d, want at most %d reads and %d writes", operation, s.reads, s.writes, maxReads, writes)
	}
	s.reads, s.writes = 0, 0
}

func publicationFixture(t *testing.T, initial Record) *publicationStore {
	t.Helper()
	file := FileStore{Path: filepath.Join(t.TempDir(), "selection.json")}
	store := &publicationStore{FileStore: file, publish: statefile.Publish}
	if _, err := store.FileStore.Update(t.Context(), func(Record) (Record, error) { return initial, nil }); err != nil {
		t.Fatal(err)
	}
	return store
}

func publishWithFailure(outcome statefile.Publication) publishRecord {
	return func(ctx context.Context, path string, data []byte) (statefile.Publication, error) {
		if err := statefile.Write(ctx, path, data); err != nil {
			return statefile.NotReplaced, err
		}
		return outcome, syscall.EIO
	}
}

func TestSuccessfulSetupAndProfileEditSkipRecoveryIO(t *testing.T) {
	for _, mode := range []string{"automatic", "email"} {
		t.Run(mode, func(t *testing.T) {
			cfg, issued := accountFixture(t)
			ctx := t.Context()
			store := publicationFixture(t, Record{})
			cfg.Store = store
			issued.Secret = ""
			delivery := Challenge{Mode: emailChallenge, ID: "sent", DeliveryRevision: 1, ExpiresAt: uint64(cfg.Now().Unix()) + 120}
			var requests []string
			cfg.Client = clientFunc(func(req *http.Request) (*http.Response, error) {
				requests = append(requests, req.URL.Path)
				switch req.URL.Path {
				case registrationEmailPath:
					return accountReply(t, http.StatusOK, delivery), nil
				case "/v1/accounts":
					return accountReply(t, http.StatusOK, issued), nil
				case "/v1/accounts/profile/nickname":
					return accountReply(t, http.StatusOK, Profile{Revision: 1, Nickname: Nickname{Value: "Alice"}}), nil
				case "/v1/accounts/profile/email":
					return accountReply(t, http.StatusOK, PendingEmail{Address: "new@example.test", Challenge: delivery}), nil
				case "/v1/accounts/profile/email/verify":
					return accountReply(t, http.StatusOK, Profile{Revision: 2, Email: "new@example.test"}), nil
				default:
					t.Fatalf("unexpected recovery request: %s", req.URL.Path)
					return nil, nil
				}
			})
			check := func(path string, writes int, err error) {
				t.Helper()
				if err != nil || len(requests) != 1 || requests[0] != path {
					t.Fatalf("%s: err=%v requests=%v", path, err, requests)
				}
				requests = nil
				store.requireIO(t, path, 2, writes)
			}
			s := testService(t, cfg)
			if len(requests) != 0 {
				t.Fatalf("cold start contacted the authority: %v", requests)
			}
			store.requireIO(t, "cold start", 1, 0)
			// The first command persists the setup secret before contacting the
			// authority, then saves either the issued credential or the delivery.
			if mode == "automatic" {
				check("/v1/accounts", 2, s.Register(ctx))
			} else {
				_, err := s.RequestEmail(ctx, "alice@example.test")
				check(registrationEmailPath, 2, err)
				check("/v1/accounts", 1, s.VerifyEmailCodeForDelivery(ctx, delivery.DeliveryRevision, "code"))
			}
			current, _ := s.Snapshot()
			check("/v1/accounts/profile/nickname", 1, s.SetNickname(ctx, current.Account, "Alice"))
			check("/v1/accounts/profile/email", 1, s.RequestProfileEmail(ctx, current.Account, "new@example.test"))
			check("/v1/accounts/profile/email/verify", 1, s.ConfirmProfileEmail(ctx, current.Account, delivery.ID, "code"))
		})
	}
}

func TestLoginPublicationDeterminesRecoveryAndShareAttribution(t *testing.T) {
	for _, tc := range []struct {
		name    string
		outcome statefile.Publication
		visible bool
		check   replacementCheck
	}{
		{"success", statefile.Replaced, true, ""},
		{"staging failed", statefile.NotReplaced, false, ""},
		{"directory sync failed", statefile.DurabilityUncertain, true, ""},
		{"replacement verified", statefile.ReplacementUnknown, true, checkProposed},
		{"original verified", statefile.ReplacementUnknown, false, checkPrevious},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, a := accountFixture(t)
			b := otherAccount(t, cfg, a)
			ctx := WithOperationID(t.Context(), "publication")
			store := publicationFixture(t, cachedRecord(a))
			if tc.outcome != statefile.Replaced {
				if tc.visible {
					store.publish = publishWithFailure(tc.outcome)
				} else {
					store.publish = func(context.Context, string, []byte) (statefile.Publication, error) { return tc.outcome, syscall.EIO }
				}
			}
			stream, err := diagnostics.NewStream(64, nil)
			if err != nil {
				t.Fatal(err)
			}
			cfg.Diagnostics = stream.Sink()
			cfg.Store = store
			s := testService(t, cfg)
			existing := s.NewShareAuthorization(ctx)
			defer existing.Close()
			requireBearer(t, &Source{share: existing, address: "primary"}, a.Ticket)
			previous := cachedRecord(a)
			store.reads = 0
			err = CommandLogin.bindFailure(previous, s.commitLogin(ctx, previous, "alice", b))
			snap, _ := s.Snapshot()
			wantReads := 1
			if tc.check != "" {
				wantReads++
			}
			if store.reads != wantReads {
				t.Fatalf("commit reads=%d want %d", store.reads, wantReads)
			}
			receipt := ResolveCommandFailure(err, snap)
			if receipt.SelectionChanged || (err == nil) != (tc.outcome == statefile.Replaced) {
				t.Fatalf("unexpected receipt: %+v", receipt)
			}
			want := a
			if tc.visible {
				want = b
				if snap.PendingLogin.ID != "" || receipt.Recovery != "" || snap.State != Ready {
					t.Fatal("published login offered another switch")
				}
				if err != nil && (receipt.Effect != ChangeApplied || receipt.Storage.Kind != StorageDurabilityUncertain || !errors.Is(err, syscall.EIO)) {
					t.Fatalf("lost durability warning: %+v", receipt)
				}
			} else if snap.PendingLogin.Context != LoginShareReady || receipt.Recovery != FinishLogin || receipt.Effect != AwaitingSave {
				t.Fatalf("original account lost its pending switch: %+v", receipt)
			}
			if snap.Credential != cachedRecord(want).selectionKey().credential {
				t.Fatal("stale device selection")
			}
			found := false
			for _, event := range drainDiagnostics(stream) {
				requirePrivateDiagnostics(t, event, store.Path, a.Secret, b.Secret, b.Ticket)
				if event.Name() == "account_local_commit" {
					fields := event.Payload()
					found = fields.Get("operation_id").Text() == "publication" && fields.Get("replacement_check").Text() == string(tc.check)
					if err != nil && fields.Get("publication").Text() != string(tc.outcome) {
						t.Fatal("missing publication phase")
					}
				}
			}
			if !found {
				t.Fatal("missing correlated commit outcome")
			}
			fresh := s.NewShareAuthorization(ctx)
			defer fresh.Close()
			requireBearer(t, &Source{share: fresh, address: "primary"}, want.Ticket)
			requireBearer(t, &Source{share: existing, address: "backup"}, a.Ticket)
		})
	}
}

func (s *publicationStore) failReadback(installed bool) {
	s.publish = func(ctx context.Context, path string, data []byte) (statefile.Publication, error) {
		s.readErr = ErrUnreadableState
		if installed {
			return publishWithFailure(statefile.ReplacementUnknown)(ctx, path, data)
		}
		return statefile.ReplacementUnknown, syscall.EIO
	}
}

func TestLoginUnconfirmedUntilStoreReadable(t *testing.T) {
	for _, installed := range []bool{false, true} {
		cfg, a := accountFixture(t)
		b := otherAccount(t, cfg, a)
		ctx := t.Context()
		previous := cachedRecord(a)
		store := publicationFixture(t, previous)
		store.failReadback(installed)
		cfg.Store = store
		s := testService(t, cfg)
		existing := s.NewShareAuthorization(ctx)
		defer existing.Close()
		requireBearer(t, &Source{share: existing, address: "primary"}, a.Ticket)
		err := CommandLogin.bindFailure(previous, s.commitLogin(ctx, previous, "alice", b))
		snap, _ := s.Snapshot()
		receipt := ResolveCommandFailure(err, snap)
		if receipt.Storage.Kind != StorageCommitUnknown || receipt.Recovery != CheckAccount || receipt.Effect != "" || receipt.SelectionChanged ||
			snap.State != StorageError || snap.PendingLogin.ID != "" || snap.Account != "" || snap.Allowance != serviceauthority.AllowanceStale {
			t.Fatalf("unverified switch made a claim: %+v", receipt)
		}
		waiting := s.NewShareAuthorization(ctx)
		defer waiting.Close()
		source := &Source{share: waiting, address: "primary"}
		if auth := source.ReserveRegistrationAuthorization(); auth.State != serviceauthority.AdmissionUserActionRequired || auth.Bearer != "" || auth.Anonymous {
			t.Fatal("unconfirmed selection authorized a new share")
		}
		requireBearer(t, &Source{share: existing, address: "backup"}, a.Ticket)
		store.readErr = nil
		if err := s.ReloadSelection(ctx); err != nil {
			t.Fatal(err)
		}
		after, _ := s.Snapshot()
		if installed {
			if after.PendingLogin.ID != "" {
				t.Fatal("stale switch after rediscovering new account")
			}
			requireBearer(t, source, b.Ticket)
		} else {
			if after.PendingLogin.Context != LoginShareReady {
				t.Fatal("lost recoverable login")
			}
			requireBearer(t, source, a.Ticket)
			store.publish = statefile.Publish
			if err := s.CompleteLogin(ctx, after.PendingLogin.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestExternalLoginSupersedesUnconfirmedSwitch(t *testing.T) {
	cfg, pending := accountFixture(t)
	external := otherAccount(t, cfg, pending)
	ctx := t.Context()
	store := publicationFixture(t, Record{})
	cfg.Store = store
	desktop := testService(t, cfg)
	id := desktop.retainLogin(ctx, Record{}, "alice", pending)
	store.failReadback(false)
	err := desktop.CompleteLogin(ctx, id)
	unknown, _ := desktop.Snapshot()
	if receipt := ResolveCommandFailure(err, unknown); receipt.Storage.Kind != StorageCommitUnknown || unknown.PendingLogin.ID != "" {
		t.Fatalf("unexpected recovery during failed readback: %+v", receipt)
	}
	waiting := desktop.NewShareAuthorization(ctx)
	defer waiting.Close()

	// The failed readback released the writer lock. A second process can
	// commit a different login before the desktop can read the file again.
	cfg.Store = store.FileStore
	cli := testService(t, cfg)
	if err := cli.commitLogin(ctx, Record{}, "bob", external); err != nil {
		t.Fatal(err)
	}
	store.readErr, store.publish = nil, statefile.Publish
	if err := desktop.ReloadSelection(ctx); err != nil {
		t.Fatal(err)
	}
	after, _ := desktop.Snapshot()
	if after.State != Ready || after.PendingLogin.ID != "" || after.Account != cachedRecord(external).selectionKey().account {
		t.Fatal("reload did not retire the superseded login")
	}
	if err := desktop.CompleteLogin(ctx, id); !errors.Is(err, ErrSuperseded) {
		t.Fatalf("stale completion: %v", err)
	}
	requireBearer(t, &Source{share: waiting, address: "primary"}, external.Ticket)
	saved, err := store.Load(ctx)
	if err != nil || !saved.sameDevice(cachedRecord(external)) {
		t.Fatalf("external login lost after stale completion: %v", err)
	}
}

func TestCompletionWithDurabilityWarningNeverReoffersCancel(t *testing.T) {
	cfg, a := accountFixture(t)
	b := otherAccount(t, cfg, a)
	ctx := t.Context()
	store := publicationFixture(t, cachedRecord(a))
	cfg.Store = store
	calls := 0
	cfg.Client = clientFunc(func(*http.Request) (*http.Response, error) {
		calls++
		return accountReply(t, http.StatusOK, b), nil
	})
	s := testService(t, cfg)
	store.publish = func(context.Context, string, []byte) (statefile.Publication, error) {
		return statefile.NotReplaced, syscall.ENOSPC
	}
	if err := s.Login(ctx, "alice", "fixture-password"); !errors.Is(err, syscall.ENOSPC) {
		t.Fatal(err)
	}
	before, _ := s.Snapshot()
	store.publish = publishWithFailure(statefile.DurabilityUncertain)
	err := s.CompleteLogin(ctx, before.PendingLogin.ID)
	after, _ := s.Snapshot()
	receipt := ResolveCommandFailure(err, after)
	if receipt.Effect != ChangeApplied || receipt.SelectionChanged || receipt.Recovery != "" || after.PendingLogin.ID != "" || after.Account == before.Account || calls != 1 {
		t.Fatalf("completion did not settle login: %+v", receipt)
	}
	if err := s.CancelLogin(ctx, before.PendingLogin.ID); !errors.Is(err, ErrSuperseded) {
		t.Fatal("obsolete cancel succeeded")
	}
	if later := ResolveCommandFailure(err, before); !later.SelectionChanged || later.Recovery != CheckAccount || later.Effect != ChangeApplied {
		t.Fatal("later selection rewrote the original receipt")
	}
}

func TestUnexpectedSelectionDuringReadbackCannotBeOverwritten(t *testing.T) {
	cfg, a := accountFixture(t)
	b := otherAccount(t, cfg, a)
	previous := cachedRecord(a)
	otherDevice := cachedRecord(a)
	otherDevice.Credential.ID[0] ^= 1
	otherDevice.Ticket = ""
	store := publicationFixture(t, previous)
	cfg.Store = store
	s := testService(t, cfg)
	store.publish = func(ctx context.Context, path string, _ []byte) (statefile.Publication, error) {
		data, err := json.Marshal(otherDevice)
		if err != nil {
			t.Fatal(err)
		}
		return publishWithFailure(statefile.ReplacementUnknown)(ctx, path, data)
	}
	ctx := t.Context()
	err := s.commitLogin(ctx, previous, "alice", b)
	now, _ := s.Snapshot()
	current, readErr := store.Load(ctx)
	if !errors.Is(err, ErrSuperseded) || readErr != nil || !current.sameDevice(otherDevice) || now.PendingLogin.ID != "" || now.Credential != otherDevice.selectionKey().credential {
		t.Fatal("concurrent device replacement was lost or treated as pending")
	}
}

func loginPublicationReceipt(t *testing.T, unreadable bool) CommandFailure {
	t.Helper()
	cfg, previous := accountFixture(t)
	issued := otherAccount(t, cfg, previous)
	initial := cachedRecord(previous)
	store := publicationFixture(t, initial)
	store.publish = publishWithFailure(statefile.DurabilityUncertain)
	if unreadable {
		store.failReadback(false)
	}
	cfg.Store = store
	s := testService(t, cfg)
	err := CommandLogin.bindFailure(initial, s.commitLogin(t.Context(), initial, "alice", issued))
	now, _ := s.Snapshot()
	return ResolveCommandFailure(err, now)
}

func TestPublishedVerificationAndRegistrationDoNotRequireAnotherSave(t *testing.T) {
	delivery, issued := publishedRegistrationReceipts(t)
	if delivery.Recovery != EnterEmailCode || issued.Effect != ChangeApplied || issued.Recovery != "" || issued.SelectionChanged {
		t.Fatalf("published verification offered another submission: %+v / %+v", delivery, issued)
	}
}

func publishedRegistrationReceipts(t *testing.T) (CommandFailure, CommandFailure) {
	t.Helper()
	cfg, issued := accountFixture(t)
	initial := Record{Issuer: base64.RawURLEncoding.EncodeToString(cfg.Root[:]), SetupSecret: issued.Secret}
	store := publicationFixture(t, initial)
	store.publish = publishWithFailure(statefile.DurabilityUncertain)
	cfg.Store = store
	challenge := Challenge{ID: "delivered", Mode: emailChallenge, DeliveryRevision: 1, ExpiresAt: uint64(cfg.Now().Unix()) + 120}
	calls := 0
	cfg.Client = clientFunc(func(request *http.Request) (*http.Response, error) {
		calls++
		if request.URL.Path == "/v1/accounts/email" {
			return accountReply(t, http.StatusOK, challenge), nil
		}
		return accountReply(t, http.StatusOK, issued), nil
	})
	s := testService(t, cfg)
	ctx := t.Context()
	_, err := s.RequestEmail(ctx, "new@example.test")
	pending, _ := s.Snapshot()
	delivery := ResolveCommandFailure(err, pending)
	if !pending.EmailCodePending {
		t.Fatalf("delivery not recognized on disk: %+v", delivery)
	}
	err = s.VerifyLatestEmailCode(ctx, "code")
	active, _ := s.Snapshot()
	receipt := ResolveCommandFailure(err, active)
	if active.State != Ready || active.Recovery != "" || calls != 2 {
		t.Fatalf("published issuance offered another registration: %+v", receipt)
	}
	return delivery, receipt
}

func TestSetupDiscoveryDuringReadbackKeepsFirstLogin(t *testing.T) {
	cfg, issued := accountFixture(t)
	ctx := t.Context()
	store := publicationFixture(t, Record{})
	cfg.Store = store
	s := testService(t, cfg)
	store.publish = func(ctx context.Context, path string, _ []byte) (statefile.Publication, error) {
		data, err := json.Marshal(Record{SetupSecret: issued.Secret})
		if err != nil {
			t.Fatal(err)
		}
		return publishWithFailure(statefile.ReplacementUnknown)(ctx, path, data)
	}
	err := s.commitLogin(ctx, Record{}, "alice", issued)
	now, _ := s.Snapshot()
	if !errors.Is(err, syscall.EIO) || now.PendingLogin.Context != LoginSignedOut || now.PendingLogin.ID == "" {
		t.Fatal("background setup displaced the pending login")
	}
	store.publish = statefile.Publish
	if err := s.CompleteLogin(ctx, now.PendingLogin.ID); err != nil {
		t.Fatal(err)
	}
}
