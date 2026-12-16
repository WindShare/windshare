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
	if op == CommandRequestProfileEmail {
		return cachedRecord(issued)
	}
	return Record{Issuer: base64.RawURLEncoding.EncodeToString(cfg.Root[:]), SetupSecret: issued.Secret}
}

func deliveredMail(op Operation, pending PendingEmail) verification {
	if op == CommandRequestProfileEmail {
		return verification{pending: pending}
	}
	return verification{proof: &Proof{Challenge: pending.Challenge}}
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
						r.Proof = &Proof{Challenge: Challenge{Mode: emailChallenge, ExpiresAt: sent.Challenge.ExpiresAt}}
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
