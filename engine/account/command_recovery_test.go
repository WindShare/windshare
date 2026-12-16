package account

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"syscall"
	"testing"

	"github.com/windshare/windshare/engine/internal/statefile"
)

func TestReadbackSettlesOnlyTheOriginalLogin(t *testing.T) {
	for _, mode := range []string{"previous", "proposed", "other device", "signed out"} {
		t.Run(mode, func(t *testing.T) {
			cfg, a := accountFixture(t)
			b := otherAccount(t, cfg, a)
			previous := cachedRecord(a)
			if mode == "signed out" {
				previous = Record{}
			}
			store := publicationFixture(t, previous)
			store.failReadback(mode == "proposed")
			cfg.Store = store
			s := testService(t, cfg)
			ctx := t.Context()
			err := CommandLogin.bindFailure(previous, s.commitLogin(ctx, previous, "ben", b))
			unknown, _ := s.Snapshot()
			pending := ResolveCommandFailure(err, unknown)
			if unknown.Selection != SelectionUnknown || pending.Storage.Kind != StorageCommitUnknown || pending.SelectionChanged || pending.Recovery != CheckAccount {
				t.Fatalf("claimed a result while unreadable: %+v", pending)
			}
			if s.ReloadSelection(ctx) == nil {
				t.Fatal("readback unexpectedly succeeded")
			}
			stillUnknown, _ := s.Snapshot()
			if pending.FollowUp(stillUnknown) != pending {
				t.Fatal("a second failure changed the result")
			}
			store.readErr = nil
			if mode == "other device" {
				replacement := previousDevice(b)
				if _, err := store.FileStore.Update(ctx, func(Record) (Record, error) { return replacement, nil }); err != nil {
					t.Fatal(err)
				}
			}
			if err := s.ReloadSelection(ctx); err != nil {
				t.Fatal(err)
			}
			current, _ := s.Snapshot()
			reads := store.reads
			got := pending.FollowUp(current)
			// Notification coalescing may hide the unreadable snapshot entirely.
			direct := ResolveCommandFailure(err, current)
			if current.Selection == SelectionUnknown || (current.Selection == SignedOut) != (mode == "signed out") || got.Attempt != (Attempt{CommandLogin, Confirmed}) || got.Storage.Kind == StorageCommitUnknown ||
				got.SelectionChanged != direct.SelectionChanged || got.Effect != direct.Effect || got.Recovery != direct.Recovery ||
				got.Storage != direct.Storage || got.FollowUp(current) != got || store.reads != reads {
				t.Fatalf("unstable resolution: %+v vs %+v", got, direct)
			}
			switch mode {
			case "proposed":
				if got.Effect != ChangeApplied || got.SelectionChanged || got.Recovery != "" || got.Storage.Kind != StorageDurabilityUncertain || current.PendingLogin.ID != "" {
					t.Fatalf("missed installed login: %+v", got)
				}
			case "other device":
				if !got.SelectionChanged || got.Effect != "" || got.Recovery != CheckAccount || current.PendingLogin.ID != "" {
					t.Fatalf("inherited another device: %+v", got)
				}
			default:
				if got.SelectionChanged || got.Recovery != FinishLogin || got.Effect != AwaitingSave || current.PendingLogin.Username != "ben" {
					t.Fatalf("lost pending login: %+v", got)
				}
			}
			wire, mErr := json.Marshal(got)
			if mErr != nil || strings.Contains(string(wire), b.Secret) || strings.Contains(string(wire), store.Path) {
				t.Fatal("private evidence reached clients")
			}
		})
	}
}

func TestReplacementLoginRequiresVerifiedSession(t *testing.T) {
	base, chris := accountFixture(t)
	ben := otherAccount(t, base, chris)
	initial := previousDevice(chris)
	for _, tc := range []struct {
		name       string
		want       RemoteOutcome
		reply      *http.Response
		requestErr error
	}{
		{"unreadable selection", NotSubmitted, nil, nil},
		{"refused", Rejected, accountReply(t, http.StatusForbidden, fault{Kind: "denied", Reason: denialCredentials}), nil},
		{"lost reply", Unconfirmed, nil, context.DeadlineExceeded},
		{"invalid session", Unconfirmed, accountReply(t, http.StatusOK, session{}), nil},
		{"verified", Confirmed, accountReply(t, http.StatusOK, chris), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := publicationFixture(t, initial)
			store.publish = func(context.Context, string, []byte) (statefile.Publication, error) {
				return statefile.NotReplaced, syscall.ENOSPC
			}
			requests := 0
			cfg := base
			cfg.Store = store
			cfg.Client = clientFunc(func(r *http.Request) (*http.Response, error) {
				requests++
				if tc.want == NotSubmitted || requests > 1 || r.URL.Path != "/v1/accounts/login" {
					t.Fatalf("unexpected request %d to %s", requests, r.URL.Path)
				}
				return tc.reply, tc.requestErr
			})
			s := testService(t, cfg)
			ctx := t.Context()
			if err := s.commitLogin(ctx, initial, "ben", ben); !errors.Is(err, syscall.ENOSPC) {
				t.Fatal(err)
			}
			before, _ := s.Snapshot()
			if tc.want == NotSubmitted {
				store.readErr = ErrUnreadableState
			}
			err := s.Login(ctx, "chris", "fixture-password")
			if got := remoteOutcome(err); got != tc.want {
				t.Fatalf("outcome %s, want %s", got, tc.want)
			}
			if tc.want == NotSubmitted {
				store.readErr = nil
				if err := s.ReloadSelection(ctx); err != nil {
					t.Fatal(err)
				}
			} else if requests != 1 {
				t.Fatalf("replacement login made %d requests, want 1", requests)
			}
			after, _ := s.Snapshot()
			if after.selectionKey() != before.selectionKey() {
				t.Fatal("failed write changed the installed device")
			}
			want := ben
			recovery := ResolveCommandFailure(err, after).Recovery
			if tc.want == Confirmed {
				want = chris
				if after.PendingLogin.Username != "chris" || after.PendingLogin.ID == before.PendingLogin.ID || recovery != FinishLogin {
					t.Fatal("verified replacement lost")
				}
				if err := s.CompleteLogin(ctx, before.PendingLogin.ID); !errors.Is(err, ErrSuperseded) {
					t.Fatal("obsolete switch was accepted")
				}
			} else if after.PendingLogin != before.PendingLogin || recovery == FinishLogin {
				t.Fatal("failed attempt replaced or claimed the prior login")
			}

			// A visible pending login is useful only if the original issuance can
			// still be committed locally after storage recovers.
			store.publish = statefile.Publish
			if err := s.CompleteLogin(ctx, after.PendingLogin.ID); err != nil {
				t.Fatal(err)
			}
			saved, err := store.Load(ctx)
			current, _ := s.Snapshot()
			if err != nil {
				t.Fatal(err)
			}
			if !saved.sameDevice(cachedRecord(want)) || current.selectionKey() != saved.selectionKey() || current.PendingLogin.ID != "" {
				t.Fatal("completed login did not persist and activate the expected device")
			}
			share := s.NewShareAuthorization(ctx)
			defer share.Close()
			requireBearer(t, &Source{share: share, address: "primary"}, want.Ticket)
		})
	}
}

func TestProfileDeliveryRecoveryFollowsMailbox(t *testing.T) {
	cfg, issued := accountFixture(t)
	initial := previousDevice(issued)
	store := &toggleWriteStore{Store: &MemoryStore{record: initial}, full: true}
	cfg.Store = store
	delivery := profileDelivery(cfg, "first", 1)
	cfg.Client = clientFunc(func(*http.Request) (*http.Response, error) { return accountReply(t, http.StatusOK, delivery), nil })
	ctx := t.Context()
	s := testService(t, cfg)
	start, _ := s.Snapshot()
	err := s.RequestProfileEmail(ctx, start.Account, delivery.Address)
	before, _ := s.Snapshot()
	receipt := ResolveCommandFailure(err, before)
	if receipt.Recovery != RequestEmailCode || before.PendingEmail != (PendingEmail{}) {
		t.Fatalf("unsaved email should require resend: %+v", receipt)
	}
	store.full = false
	if err := testService(t, cfg).commitLogin(ctx, initial, "alice", issued); err != nil {
		t.Fatal(err)
	}
	if err := s.ReloadSelection(ctx); err != nil {
		t.Fatal(err)
	}
	after, _ := s.Snapshot()
	got := receipt.FollowUp(after)
	if before.Credential == after.Credential || after.PendingEmail != (PendingEmail{}) || got.SelectionChanged || got.Recovery != RequestEmailCode || ResolveCommandFailure(err, after).Recovery != RequestEmailCode {
		t.Fatalf("same account lost its resend advice: %+v", got)
	}
}

func TestRegistrationWarningBelongsToTheInstalledDevice(t *testing.T) {
	_, issued := accountFixture(t)
	_, receipt := publishedRegistrationReceipts(t)
	device := cachedRecord(issued).selectionKey()
	original := Snapshot{Selection: Selected, State: Ready, Account: device.account, Credential: device.credential}
	if receipt.FollowUp(original) != receipt {
		t.Fatal("original device lost its warning")
	}
	replacement := original
	replacement.Credential = "replacement"
	changed := receipt.FollowUp(replacement)
	if !changed.SelectionChanged || changed.Attempt != receipt.Attempt || changed.Effect != ChangeApplied || changed.FollowUp(original) != changed {
		t.Fatal("old registration attached to a different credential or revived on return")
	}
}

func TestRegistrationFormRejectsReplacedDeliveryOnTheExistingRead(t *testing.T) {
	cfg, issued := accountFixture(t)
	ctx := t.Context()
	first := Challenge{ID: "first", Mode: emailChallenge, DeliveryRevision: 1, ExpiresAt: uint64(cfg.Now().Unix()) + 120}
	shared := &MemoryStore{record: Record{SetupSecret: issued.Secret, Proof: &Proof{Challenge: first}}}
	store := &selectionCountingStore{Store: shared}
	cfg.Store = store
	requests := 0
	cfg.Client = clientFunc(func(r *http.Request) (*http.Response, error) {
		requests++
		var body struct{ Challenge, Solution string }
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Challenge != "second" || body.Solution != "second-code" {
			t.Fatal("submitted obsolete form")
		}
		return accountReply(t, http.StatusOK, issued), nil
	})
	desktop := testService(t, cfg)
	before, _ := desktop.Snapshot()
	if _, err := shared.Update(ctx, func(record Record) (Record, error) {
		next := first
		next.ID = "second"
		next.DeliveryRevision++
		record.Proof = &Proof{Challenge: next}
		return record, nil
	}); err != nil {
		t.Fatal(err)
	}
	err := desktop.VerifyEmailCodeForDelivery(ctx, before.RegistrationCodeRevision, "first-code")
	after, _ := desktop.Snapshot()
	receipt := ResolveCommandFailure(err, after)
	if receipt.Attempt.Outcome != NotSubmitted || receipt.Recovery != EnterEmailCode || receipt.Code != FailureSetupChanged ||
		requests != 0 || store.reads != 2 || store.updates != 0 || after.RegistrationCodeRevision != 2 {
		t.Fatalf("stale form: %+v", receipt)
	}
	if err := desktop.VerifyEmailCodeForDelivery(ctx, after.RegistrationCodeRevision, "second-code"); err != nil || requests != 1 || store.reads != 3 || store.updates != 1 {
		t.Fatalf("fresh form: err=%v requests=%d reads=%d writes=%d", err, requests, store.reads, store.updates)
	}
}

func TestReadbackDistinguishesStoredAndUnsavedDelivery(t *testing.T) {
	for _, mode := range []string{"stored", "unsaved", "stored over prior", "unsaved over prior", "new setup"} {
		t.Run(mode, func(t *testing.T) {
			cfg, issued := accountFixture(t)
			ctx := t.Context()
			now := uint64(cfg.Now().Unix())
			initial := Record{Issuer: base64.RawURLEncoding.EncodeToString(cfg.Root[:]), SetupSecret: issued.Secret}
			hasPrior := mode == "stored over prior" || mode == "unsaved over prior"
			if hasPrior {
				initial.Proof = &Proof{Challenge: Challenge{ID: "prior", Mode: emailChallenge, DeliveryRevision: 1, ExpiresAt: now + 120}}
			}
			store := publicationFixture(t, initial)
			cfg.Store = store
			stored := mode == "stored" || mode == "stored over prior"
			store.failReadback(stored)
			challenge := Challenge{ID: "delivered", Mode: emailChallenge, DeliveryRevision: 2, ExpiresAt: now + 120}
			requests := 0
			cfg.Client = clientFunc(func(*http.Request) (*http.Response, error) {
				requests++
				return accountReply(t, http.StatusOK, challenge), nil
			})
			s := testService(t, cfg)
			_, err := s.RequestEmail(ctx, "new@example.test")
			unknown, _ := s.Snapshot()
			pending := ResolveCommandFailure(err, unknown)
			if unknown.Selection != SelectionUnknown || pending.Storage.Kind != StorageCommitUnknown {
				t.Fatalf("missing unresolved write: %+v", pending)
			}
			store.readErr = nil
			if mode == "new setup" {
				other := base64.RawURLEncoding.EncodeToString(make([]byte, 32))
				if _, err := store.FileStore.Update(ctx, func(Record) (Record, error) {
					return Record{SetupSecret: other}, nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			if err := s.ReloadSelection(ctx); err != nil {
				t.Fatal(err)
			}
			current, _ := s.Snapshot()
			got := pending.FollowUp(current)
			if got != ResolveCommandFailure(err, current) || got.Attempt != (Attempt{CommandEmail, Confirmed}) ||
				got.SelectionChanged || got.Storage.Kind == StorageCommitUnknown || requests != 1 {
				t.Fatalf("lost the confirmed delivery on readback: %+v", got)
			}
			switch mode {
			case "stored", "stored over prior":
				if got.Storage.Kind != StorageDurabilityUncertain || got.Recovery != EnterEmailCode || current.registrationCodeID != challenge.ID {
					t.Fatalf("stored code was not adopted: %+v code=%q", got, current.registrationCodeID)
				}
			case "unsaved", "unsaved over prior":
				if got.Storage.Kind != StorageWriteFailed || got.Recovery != RequestEmailCode || current.EmailCodePending {
					t.Fatalf("unsaved delivery must request a new code without reviving prior delivery: %+v pending=%v", got, current.EmailCodePending)
				}
			default:
				if got.Code != FailureSetupChanged || got.Recovery != "" || current.EmailCodePending {
					t.Fatalf("replaced setup inherited the old delivery: %+v", got)
				}
			}
		})
	}
}

func TestDelayedRegistrationReadbackNeverReplaysTheCode(t *testing.T) {
	for _, installed := range []bool{true, false} {
		cfg, issued := accountFixture(t)
		challenge := Challenge{ID: "first", Mode: emailChallenge, DeliveryRevision: 1, ExpiresAt: uint64(cfg.Now().Unix()) + 120}
		store := publicationFixture(t, Record{SetupSecret: issued.Secret, Proof: &Proof{Challenge: challenge}})
		store.failReadback(installed)
		cfg.Store = store
		requests := 0
		cfg.Client = clientFunc(func(*http.Request) (*http.Response, error) {
			requests++
			return accountReply(t, http.StatusOK, issued), nil
		})
		s := testService(t, cfg)
		err := s.VerifyEmailCodeForDelivery(t.Context(), challenge.DeliveryRevision, "typed")
		unknown, _ := s.Snapshot()
		pending := ResolveCommandFailure(err, unknown)
		if unknown.Selection != SelectionUnknown || pending.Storage.Kind != StorageCommitUnknown || pending.Effect != "" {
			t.Fatalf("premature registration outcome: %+v", pending)
		}
		store.readErr = nil
		if err := s.ReloadSelection(t.Context()); err != nil {
			t.Fatal(err)
		}
		current, _ := s.Snapshot()
		got := pending.FollowUp(current)
		if got != ResolveCommandFailure(err, current) || got.Attempt != (Attempt{CommandVerify, Confirmed}) ||
			got.SelectionChanged || current.EmailCodePending || requests != 1 {
			t.Fatalf("replayed or lost a confirmed registration: %+v", got)
		}
		if installed {
			if current.Selection != Selected || got.Effect != ChangeApplied || got.Recovery != "" || got.Storage.Kind != StorageDurabilityUncertain {
				t.Fatalf("lost installed credential: %+v", got)
			}
		} else if current.Selection != SignedOut || got.Effect != AwaitingSave || got.Recovery != ResumeRegistration || current.Recovery != ResumeRegistration {
			t.Fatalf("lost registration lookup: %+v state=%s advice=%s", got, current.State, current.Recovery)
		}
	}
}
