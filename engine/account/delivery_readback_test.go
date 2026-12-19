package account

import (
	"context"
	"encoding/base64"
	"net/http"
	"testing"
	"time"

	"github.com/windshare/windshare/engine/internal/statefile"
)

func deliveryOwner(cfg Config, issued session, op Operation) Record {
	if op == CommandRequestProfileEmail || op == CommandConfirmProfileEmail {
		return cachedRecord(issued)
	}
	return Record{Issuer: base64.RawURLEncoding.EncodeToString(cfg.Root[:]), SetupSecret: issued.Secret}
}

func deliveredMail(op Operation, pending PendingEmail) verification {
	if op == CommandRequestProfileEmail || op == CommandConfirmProfileEmail {
		return verification{pending: pending}
	}
	return verification{registration: &RegistrationStep{Challenge: pending.Challenge}}
}

func retryDelivery(ctx context.Context, s *Service, op Operation, mail PendingEmail) error {
	status, _ := s.Snapshot()
	switch op {
	case CommandEmail:
		_, err := s.RequestEmail(ctx, mail.Address)
		return err
	case CommandVerify:
		return s.VerifyEmailCodeForDelivery(ctx, mail.Challenge.DeliveryRevision, "answer")
	case CommandRequestProfileEmail:
		return s.RequestProfileEmail(ctx, status.Account, mail.Address)
	default:
		return s.ConfirmProfileEmail(ctx, status.Account, mail.Challenge.ID, "answer")
	}
}

// A concurrent read can hide the selection before a confirmed send fails
// to save. The failed read says nothing about the lifetime of the delivery.
func TestDeliveryAdviceAfterUnreadableSelection(t *testing.T) {
	for _, op := range []Operation{CommandEmail, CommandRequestProfileEmail} {
		t.Run(string(op), func(t *testing.T) {
			cfg, issued := accountFixture(t)
			ctx := t.Context()
			now := cfg.Now()
			cfg.Now = func() time.Time { return now }
			store := &interruptedSelectionStore{}
			store.record = deliveryOwner(cfg, issued, op)
			cfg.Store = store
			sent := profileDelivery(cfg, "sent", 1)
			var s *Service
			requests := 0
			cfg.Client = clientFunc(func(*http.Request) (*http.Response, error) {
				requests++
				store.setError(ErrUnreadableState)
				if s.ReloadSelection(ctx) == nil {
					t.Fatal("expected a failed read during delivery")
				}
				if op == CommandRequestProfileEmail {
					return accountReply(t, http.StatusOK, sent), nil
				}
				return accountReply(t, http.StatusOK, sent.Challenge), nil
			})
			s = testService(t, cfg)
			err := retryDelivery(ctx, s, op, sent)
			unknown, _ := s.Snapshot()
			pending := ResolveCommandFailure(err, unknown)
			if unknown.Selection != SelectionUnknown || pending.Attempt != (Attempt{op, Confirmed}) ||
				pending.Storage.Kind != StorageReadFailed || pending.Recovery != CheckAccount {
				t.Fatalf("selection=%s attempt=%+v storage=%s recovery=%s", unknown.Selection, pending.Attempt, pending.Storage.Kind, pending.Recovery)
			}

			store.setError(nil)
			check := func(want RecoveryAction) Snapshot {
				t.Helper()
				if err := s.ReloadSelection(ctx); err != nil {
					t.Fatal(err)
				}
				current, _ := s.Snapshot()
				got := pending.FollowUp(current)
				direct := ResolveCommandFailure(err, current)
				if got != direct || got.Recovery != want || got.Storage != pending.Storage ||
					got.Attempt != pending.Attempt || requests != 1 {
					t.Fatalf("want %q, follow-up=%q direct=%q storage=%s attempt=%+v requests=%d",
						want, got.Recovery, direct.Recovery, got.Storage.Kind, got.Attempt, requests)
				}
				return current
			}
			live := check(UseSessionCode)
			if live.deliveryID(op) != sent.Challenge.ID || pending.FollowUp(live).FollowUp(unknown) != pending {
				t.Fatal("the original delivery must survive another read interruption")
			}
			publish := func(mail PendingEmail) {
				t.Helper()
				if _, err := store.Update(ctx, func(r Record) (Record, error) {
					return deliveredMail(op, mail).apply(r), nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			publish(sent)
			stored := check(EnterEmailCode)
			now = time.Unix(int64(sent.Challenge.ExpiresAt), 0)
			check(RequestEmailCode)
			publish(profileDelivery(cfg, "replacement", 2))
			replaced := check("")
			withdrawn := pending.FollowUp(replaced)
			if withdrawn.FollowUp(unknown).FollowUp(stored) != withdrawn {
				t.Fatal("a later read revived a superseded delivery")
			}
		})
	}
}

func TestCheckpointReadbackDoesNotClaimSubmission(t *testing.T) {
	for _, op := range []Operation{CommandEmail, CommandVerify, CommandRequestProfileEmail, CommandConfirmProfileEmail} {
		for _, tc := range []struct {
			name      string
			installed bool
			storage   StorageKind
			recovery  RecoveryAction
		}{
			{"visible", true, StorageDurabilityUncertain, EnterEmailCode},
			{"absent", false, StorageWriteFailed, UseSessionCode},
		} {
			t.Run(string(op)+"/"+tc.name, func(t *testing.T) {
				cfg, issued := accountFixture(t)
				ctx := t.Context()
				now := cfg.Now()
				cfg.Now = func() time.Time { return now }
				base := deliveryOwner(cfg, issued, op)
				store := publicationFixture(t, base)
				store.failReadback(tc.installed)
				cfg.Store = store
				cfg.Client = clientFunc(func(*http.Request) (*http.Response, error) {
					t.Fatal("a failed checkpoint must stop before submission")
					return nil, nil
				})
				s := testService(t, cfg)
				mail := profileDelivery(cfg, "session", 2)
				s.retainVerification(ctx, base, deliveredMail(op, mail))

				err := retryDelivery(ctx, s, op, mail)
				unknown, _ := s.Snapshot()
				initial := ResolveCommandFailure(err, unknown)
				if initial.Storage.Kind != StorageCommitUnknown || initial.Recovery != CheckAccount ||
					initial.Attempt != (Attempt{op, NotSubmitted}) {
					t.Fatalf("unresolved checkpoint: %+v", initial)
				}

				store.readErr = nil
				if err := s.ReloadSelection(ctx); err != nil {
					t.Fatal(err)
				}
				current, _ := s.Snapshot()
				got := initial.FollowUp(current)
				if got != ResolveCommandFailure(err, current) || got.Attempt != initial.Attempt ||
					got.Storage.Kind != tc.storage || got.Recovery != tc.recovery ||
					current.deliveryID(op) != mail.Challenge.ID || store.writes != 1 {
					t.Fatalf("checkpoint readback: %+v, writes=%d", got, store.writes)
				}

				now = time.Unix(int64(mail.Challenge.ExpiresAt), 0)
				expired, _ := s.Snapshot()
				late := got.FollowUp(expired)
				if late != ResolveCommandFailure(err, expired) || late.Attempt != initial.Attempt ||
					late.Storage != got.Storage || late.Recovery != RequestEmailCode || late.Feedback == FeedbackRetired {
					t.Fatalf("expiry changed the checkpoint outcome: %+v", late)
				}
			})
		}
	}
}

func TestRestoredFileRequiresAnotherCheckpoint(t *testing.T) {
	for _, op := range []Operation{CommandEmail, CommandVerify, CommandRequestProfileEmail, CommandConfirmProfileEmail} {
		t.Run(string(op), func(t *testing.T) {
			cfg, issued := accountFixture(t)
			ctx := t.Context()
			base := deliveryOwner(cfg, issued, op)
			mail := profileDelivery(cfg, "latest", 2)
			latest := deliveredMail(op, mail).apply(base)
			older := deliveredMail(op, profileDelivery(cfg, "older", 1)).apply(base)
			disk := &MemoryStore{record: latest}
			cfg.Store = fullAccountStore{disk}
			cfg.Client = clientFunc(func(*http.Request) (*http.Response, error) {
				t.Fatal("an older file cannot establish publication of the current delivery")
				return nil, nil
			})
			s := testService(t, cfg)
			replace := func(record Record, source deliverySource) Snapshot {
				t.Helper()
				_, changed := s.Snapshot()
				if _, err := disk.Update(ctx, func(Record) (Record, error) { return record, nil }); err != nil {
					t.Fatal(err)
				}
				if err := s.ReloadSelection(ctx); err != nil {
					t.Fatal(err)
				}
				select {
				case <-changed:
				default:
					t.Fatal("observers missed a change in delivery persistence")
				}
				snap, _ := s.Snapshot()
				if snap.deliverySource != source || snap.deliveryID(op) != mail.Challenge.ID {
					t.Fatalf("delivery source=%v, want %v for the latest mail", snap.deliverySource, source)
				}
				return snap
			}
			replace(older, sessionDelivery)
			err := retryDelivery(ctx, s, op, mail)
			current, _ := s.Snapshot()
			got := ResolveCommandFailure(err, current)
			if got.Attempt != (Attempt{op, NotSubmitted}) || got.Storage.Kind != StorageFull || got.Recovery != UseSessionCode {
				t.Fatalf("retry lost the session delivery: %+v", got)
			}
			published := replace(latest, storedDelivery)
			if got.FollowUp(published).Recovery != EnterEmailCode {
				t.Fatal("same delivery still requires session recovery after publication")
			}
		})
	}
}

func TestRegistrationDeliveryAfterFileRestore(t *testing.T) {
	config, issued := accountFixture(t)
	base := deliveryOwner(config, issued, CommandEmail)
	mail := profileDelivery(config, "current", 2)
	saved := deliveredMail(CommandEmail, mail).apply(base)
	prompt := &RegistrationStep{Challenge: Challenge{Mode: emailChallenge, ExpiresAt: mail.Challenge.ExpiresAt}}
	for _, tc := range []struct {
		name  string
		prior verification
	}{
		{"setup", verification{}},
		{"email prompt", verification{registration: prompt}},
		{"older retirement", verification{registration: prompt, retired: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			cfg := config
			prior := tc.prior.apply(base)
			store := &MemoryStore{record: saved}
			cfg.Store = store
			calls := 0
			cfg.Client = clientFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				checkpoint, err := store.Load(req.Context())
				if err != nil || req.URL.Path != "/v1/accounts" || checkpoint.registrationChallenge() != mail.Challenge {
					t.Fatalf("verification did not checkpoint the original delivery: %v", err)
				}
				return accountReply(t, http.StatusOK, issued), nil
			})
			s := testService(t, cfg)
			if _, err := store.Update(ctx, func(Record) (Record, error) { return prior, nil }); err != nil {
				t.Fatal(err)
			}
			if err := s.ReloadSelection(ctx); err != nil {
				t.Fatal(err)
			}
			current, _ := s.Snapshot()
			if current.deliverySource != sessionDelivery || current.registrationCodeID != mail.Challenge.ID || current.Recovery != EnterEmailCode {
				t.Fatalf("lost live delivery after restore: source=%v recovery=%q", current.deliverySource, current.Recovery)
			}
			if err := s.VerifyEmailCodeForDelivery(ctx, mail.Challenge.DeliveryRevision, "answer"); err != nil || calls != 1 {
				t.Fatalf("verification after restore: %v, requests=%d", err, calls)
			}
		})
	}
}

func TestSessionDeliveryExpiresDuringCheckpoint(t *testing.T) {
	cfg, issued := accountFixture(t)
	ctx := t.Context()
	now := cfg.Now()
	cfg.Now = func() time.Time { return now }
	base := cachedRecord(issued)
	pending := profileDelivery(cfg, "session", 1)
	store := publicationFixture(t, base)
	store.publish = func(ctx context.Context, path string, data []byte) (statefile.Publication, error) {
		now = time.Unix(int64(pending.Challenge.ExpiresAt), 0)
		return statefile.Publish(ctx, path, data)
	}
	cfg.Store = store
	cfg.Client = clientFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("submitted a code that expired while saving")
		return nil, nil
	})
	s := testService(t, cfg)
	s.retainVerification(ctx, base, verification{pending: pending})
	before, _ := s.Snapshot()
	err := s.ConfirmProfileEmail(ctx, before.Account, pending.Challenge.ID, "answer")
	after, _ := s.Snapshot()
	got := ResolveCommandFailure(err, after)
	if store.writes != 1 || got.Attempt.Outcome != NotSubmitted || got.Recovery != RequestEmailCode || after.PendingEmail != (PendingEmail{}) {
		t.Fatalf("expired during checkpoint: writes=%d receipt=%+v", store.writes, got)
	}
}

func TestResendCheckpointDefersToConcurrentDelivery(t *testing.T) {
	for _, op := range []Operation{CommandEmail, CommandRequestProfileEmail} {
		t.Run(string(op), func(t *testing.T) {
			cfg, issued := accountFixture(t)
			ctx := t.Context()
			base := deliveryOwner(cfg, issued, op)
			cfg.Store = &MemoryStore{record: base}
			s := testService(t, cfg)
			local := deliveredMail(op, profileDelivery(cfg, "session", 1))
			s.retainVerification(ctx, base, local)
			input := local.apply(base)
			// Another process sends after selection, before the resend checkpoint.
			latest := deliveredMail(op, profileDelivery(cfg, "latest", 2))
			if _, err := cfg.Store.Update(ctx, func(r Record) (Record, error) { return latest.apply(r), nil }); err != nil {
				t.Fatal(err)
			}
			err := s.prepareDelivery(ctx, input, replaceDelivery)
			current, _ := s.Snapshot()
			got := ResolveCommandFailure(op.bindFailure(input, err), current)
			if got.Attempt != (Attempt{op, NotSubmitted}) || got.Code != FailureSetupChanged ||
				got.Recovery != EnterEmailCode || current.delivery != latest.deliveryKey() {
				t.Fatalf("stale resend: %+v", got)
			}

			// An observer may miss the entire lifetime of the concurrent send.
			// The user's own request was stopped, so it still needs feedback.
			if _, err := cfg.Store.Update(ctx, func(r Record) (Record, error) {
				next := retireVerification(r)
				if op == CommandEmail {
					next.registration = &RegistrationStep{Challenge: Challenge{Mode: emailChallenge, ExpiresAt: latest.challenge().ExpiresAt}}
				}
				return next.apply(r), nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := s.ReloadSelection(ctx); err != nil {
				t.Fatal(err)
			}
			expired, _ := s.Snapshot()
			late := ResolveCommandFailure(op.bindFailure(input, err), expired)
			if late != got.FollowUp(expired) || late.Recovery != RequestEmailCode || late.Feedback == FeedbackRetired {
				t.Fatalf("resend disappeared after concurrent retirement: %+v", late)
			}
		})
	}
}

// A second writer can publish a delivery after the original read but before
// the authority accepts this send. Its revision was never in the input record.
func TestDeliveryReadbackAfterConcurrentSend(t *testing.T) {
	for _, op := range []Operation{CommandEmail, CommandRequestProfileEmail} {
		for _, mode := range []string{"older", "older over prior", "published", "different id", "retired", "newer", "other owner"} {
			t.Run(string(op)+"/"+mode, func(t *testing.T) {
				cfg, issued := accountFixture(t)
				ctx := t.Context()
				profile := op == CommandRequestProfileEmail
				initial := deliveryOwner(cfg, issued, op)
				withMail := func(r Record, mail PendingEmail) Record {
					return deliveredMail(op, mail).apply(r)
				}
				if mode == "older over prior" {
					initial = withMail(initial, profileDelivery(cfg, "prior", 1))
				}
				store := publicationFixture(t, initial)
				store.failReadback(mode == "published")
				cfg.Store = store
				write := func(r Record) {
					t.Helper()
					if _, err := store.FileStore.Update(ctx, func(Record) (Record, error) { return r, nil }); err != nil {
						t.Fatal(err)
					}
				}
				sent := profileDelivery(cfg, "sent", 3)
				calls := 0
				cfg.Client = clientFunc(func(*http.Request) (*http.Response, error) {
					calls++
					write(withMail(initial, profileDelivery(cfg, "interleaved", 2)))
					if profile {
						return accountReply(t, http.StatusOK, sent), nil
					}
					return accountReply(t, http.StatusOK, sent.Challenge), nil
				})
				s := testService(t, cfg)
				before, _ := s.Snapshot()
				var err error
				if profile {
					err = s.RequestProfileEmail(ctx, before.Account, sent.Address)
				} else {
					_, err = s.RequestEmail(ctx, sent.Address)
				}
				unknown, _ := s.Snapshot()
				pending := ResolveCommandFailure(err, unknown)
				if unknown.Selection != SelectionUnknown || pending.Storage.Kind != StorageCommitUnknown || pending.Recovery != CheckAccount {
					t.Fatalf("unresolved publication: %+v", pending)
				}
				if s.ReloadSelection(ctx) == nil {
					t.Fatal("unreadable store resolved the publication")
				}
				store.readErr = nil
				wantID, wantRecovery, wantStorage := sent.Challenge.ID, UseSessionCode, StorageWriteFailed
				switch mode {
				case "published":
					wantID, wantRecovery, wantStorage = sent.Challenge.ID, EnterEmailCode, StorageDurabilityUncertain
				case "different id":
					write(withMail(initial, profileDelivery(cfg, "other", 3)))
				case "retired":
					wantID, wantRecovery = "", RequestEmailCode
					r := retireVerification(withMail(initial, sent)).apply(initial)
					if !profile {
						r.Registration = &RegistrationStep{Challenge: Challenge{Mode: emailChallenge, ExpiresAt: sent.Challenge.ExpiresAt}}
					}
					write(r)
				case "newer":
					write(withMail(initial, profileDelivery(cfg, "latest", 4)))
					wantID, wantRecovery = "latest", ""
				case "other owner":
					other := otherAccount(t, cfg, issued)
					r := Record{Issuer: initial.Issuer, SetupSecret: base64.RawURLEncoding.EncodeToString(make([]byte, 32))}
					if profile {
						r = cachedRecord(other)
					}
					write(withMail(r, profileDelivery(cfg, "independent", 1)))
					wantID, wantRecovery, wantStorage = "independent", "", ""
					if profile {
						wantRecovery = CheckAccount
					}
				}
				if reloadErr := s.ReloadSelection(ctx); reloadErr != nil {
					t.Fatal(reloadErr)
				}
				current, _ := s.Snapshot()
				got := pending.FollowUp(current)
				if current.deliveryID(op) != wantID || got.Storage.Kind != wantStorage || got.Recovery != wantRecovery ||
					got != ResolveCommandFailure(err, current) || got.Attempt != (Attempt{op, Confirmed}) || calls != 1 {
					t.Fatalf("active=%q recovery=%q storage=%q calls=%d", current.deliveryID(op), got.Recovery, got.Storage.Kind, calls)
				}
				if wantRecovery == UseSessionCode {
					// A later checkpoint can settle the same delivery without changing
					// the visible form. Its receipt still needs a new observation.
					_, changed := s.Snapshot()
					write(withMail(initial, sent))
					if reloadErr := s.ReloadSelection(ctx); reloadErr != nil {
						t.Fatal(reloadErr)
					}
					select {
					case <-changed:
					default:
						t.Fatal("publication did not notify observers")
					}
					settled, _ := s.Snapshot()
					if got.FollowUp(settled).Recovery != EnterEmailCode || settled.deliveryID(op) != sent.Challenge.ID {
						t.Fatal("a confirmed checkpoint still requires session-only recovery")
					}
				}
				if wantID == "" {
					if !profile && (current.State != EmailRequired || current.Recovery != RequestEmailCode) {
						t.Fatalf("lost email step: %s %s", current.State, current.Recovery)
					}
					if profile {
						err = s.ConfirmProfileEmail(ctx, before.Account, "interleaved", "answer")
					} else {
						err = s.VerifyLatestEmailCode(ctx, "answer")
					}
					if err == nil || calls != 1 {
						t.Fatalf("submitted an obsolete challenge: err=%v calls=%d", err, calls)
					}
				}
			})
		}
	}
}
