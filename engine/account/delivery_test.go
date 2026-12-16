package account

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"syscall"
	"testing"
)

func TestRegistrationDeliverySurvivesConcurrentPrompt(t *testing.T) {
	for _, mode := range []string{"initial", "expired", "unsaved"} {
		t.Run(mode, func(t *testing.T) {
			cfg, issued := accountFixture(t)
			ctx := t.Context()
			now := uint64(cfg.Now().Unix())
			initial := Record{Issuer: base64.RawURLEncoding.EncodeToString(cfg.Root[:]), SetupSecret: issued.Secret}
			if mode == "expired" {
				initial.Proof = &Proof{Challenge: Challenge{Mode: emailChallenge, ID: "expired", ExpiresAt: now, DeliveryRevision: 7}}
			}
			disk := FileStore{Path: filepath.Join(t.TempDir(), "account.json")}
			if _, err := disk.Update(ctx, func(Record) (Record, error) { return initial, nil }); err != nil {
				t.Fatal(err)
			}
			cfg.Store = disk
			prompt := Challenge{Mode: emailChallenge, ExpiresAt: now + 900}
			cfg.Client = clientFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path != "/v1/accounts" {
					t.Fatalf("refresh contacted %s", req.URL.Path)
				}
				return accountReply(t, http.StatusPreconditionRequired, fault{Kind: "verification", Challenge: prompt}), nil
			})
			other := testService(t, cfg)
			refresh := func() {
				t.Helper()
				if outcome, err := other.RefreshOnce(ctx); err != nil || outcome != RefreshNeedsEmail {
					t.Fatalf("registration refresh: %s, %v", outcome, err)
				}
			}

			writes := &toggleWriteStore{Store: disk, full: mode == "unsaved"}
			counted := &selectionCountingStore{Store: writes}
			cfg.Store = counted
			delivered := Challenge{Mode: emailChallenge, ID: "delivered", ExpiresAt: now + 890, DeliveryRevision: 8}
			resent := Challenge{Mode: emailChallenge, ID: "resent", ExpiresAt: now + 895, DeliveryRevision: 9}
			requests := 0
			cfg.Client = clientFunc(func(req *http.Request) (*http.Response, error) {
				requests++
				if req.URL.Path == "/v1/accounts/email" {
					if mode != "unsaved" {
						refresh()
						return accountReply(t, http.StatusOK, delivered), nil
					}
					if requests == 1 {
						return accountReply(t, http.StatusOK, delivered), nil
					}
					return accountReply(t, http.StatusOK, resent), nil
				}
				expected := delivered.ID
				if mode == "unsaved" {
					expected = resent.ID
				}
				var input struct{ Challenge, Solution string }
				if req.URL.Path != "/v1/accounts" || json.NewDecoder(req.Body).Decode(&input) != nil ||
					input.Challenge != expected || input.Solution != "code" {
					t.Fatal("verification did not submit the accepted delivery")
				}
				return accountReply(t, http.StatusOK, issued), nil
			})
			sender := testService(t, cfg)
			_, err := sender.RequestEmail(ctx, "new@example.test")
			if mode == "unsaved" {
				if !errors.Is(err, syscall.ENOSPC) {
					t.Fatal(err)
				}
				writes.full = false
				refresh()
			} else if err != nil {
				t.Fatal(err)
			}
			if err := sender.ReloadSelection(ctx); err != nil {
				t.Fatal(err)
			}
			status, _ := sender.Snapshot()
			if mode == "unsaved" {
				if status.EmailCodePending || status.State != EmailRequired || status.Recovery != RequestEmailCode ||
					ResolveCommandFailure(err, status).Recovery != RequestEmailCode {
					t.Fatalf("unsaved delivery must require a new email: state=%s recovery=%s", status.State, status.Recovery)
				}
				if err := sender.VerifyLatestEmailCode(ctx, "code"); !errors.Is(err, errEmailRequired) || requests != 1 {
					t.Fatalf("unsaved delivery was verified: %v, requests=%d", err, requests)
				}
				if _, err := sender.RequestEmail(ctx, "new@example.test"); err != nil {
					t.Fatalf("resend after storage recovery: %v", err)
				}
				counted.reads, counted.updates = 0, 0
				if err := sender.VerifyLatestEmailCode(ctx, "code"); err != nil || requests != 3 || counted.reads != 1 || counted.updates != 1 {
					t.Fatalf("verify: %v, requests=%d reads=%d updates=%d", err, requests, counted.reads, counted.updates)
				}
				return
			}
			if status.registrationCodeID != delivered.ID || status.Recovery != EnterEmailCode {
				t.Fatal("prompt displaced accepted delivery")
			}

			counted.reads, counted.updates = 0, 0
			if err := sender.VerifyLatestEmailCode(ctx, "code"); err != nil || requests != 2 || counted.reads != 1 || counted.updates != 1 {
				t.Fatalf("verify: %v, requests=%d reads=%d updates=%d", err, requests, counted.reads, counted.updates)
			}
		})
	}
}

func TestConcurrentDeliveriesFollowAuthorityCommitOrder(t *testing.T) {
	for _, scope := range []string{"registration", "profile"} {
		for _, order := range []string{"accepted first", "accepted last", "newer retired"} {
			t.Run(scope+"/"+order, func(t *testing.T) {
				cfg, issued := accountFixture(t)
				ctx := t.Context()
				initial := Record{SetupSecret: issued.Secret}
				if scope == "profile" {
					initial = cachedRecord(issued)
				}
				cfg.Store = &MemoryStore{record: initial}
				now := uint64(cfg.Now().Unix())
				early := Challenge{Mode: emailChallenge, ID: "early-reply", DeliveryRevision: 10, ExpiresAt: now + 900}
				late := Challenge{Mode: emailChallenge, ID: "late-reply", DeliveryRevision: 9, ExpiresAt: now + 900}
				if order == "accepted last" {
					// The slow provider accepted the older request last.
					late.DeliveryRevision = 11
					late.ExpiresAt--
				}
				send := func(s *Service, address string) error {
					if scope == "profile" {
						status, _ := s.Snapshot()
						return s.RequestProfileEmail(ctx, status.Account, address)
					}
					_, err := s.RequestEmail(ctx, address)
					return err
				}
				reply := func(challenge Challenge, address string) *http.Response {
					if scope == "profile" {
						return accountReply(t, http.StatusOK, PendingEmail{Address: address, Challenge: challenge})
					}
					return accountReply(t, http.StatusOK, challenge)
				}
				const firstAddress, secondAddress = "first@example.test", "second@example.test"
				cfg.Client = clientFunc(func(req *http.Request) (*http.Response, error) {
					switch req.URL.Path {
					case "/v1/accounts":
						return accountReply(t, http.StatusPreconditionRequired, fault{Kind: "verification", Challenge: Challenge{Mode: emailChallenge, ExpiresAt: now + 900}}), nil
					case "/v1/accounts/profile/email/verify":
						return accountReply(t, http.StatusBadRequest, fault{Kind: "email_code_rejected"}), nil
					case ticketPath:
						return accountReply(t, http.StatusOK, issued), nil
					}
					return reply(early, secondAddress), nil
				})
				other := testService(t, cfg)
				cfg.Client = clientFunc(func(*http.Request) (*http.Response, error) {
					if err := send(other, secondAddress); err != nil {
						t.Fatal(err)
					}
					if order == "newer retired" {
						var err error
						if scope == "profile" {
							status, _ := other.Snapshot()
							err = other.ConfirmProfileEmail(ctx, status.Account, early.ID, "expired")
						} else {
							err = other.VerifyLatestEmailCode(ctx, "expired")
						}
						if DescribeFailure(err).Code != FailureEmailCodeRejected {
							t.Fatalf("unexpected verification result: %v", err)
						}
						if _, err := other.RefreshOnce(ctx); err != nil {
							t.Fatal(err)
						}
					}
					return reply(late, firstAddress), nil
				})
				sender := testService(t, cfg)
				err := send(sender, firstAddress)
				want, address := early, secondAddress
				if order == "accepted last" {
					if err != nil {
						t.Fatal(err)
					}
					want, address = late, firstAddress
				} else if !errors.Is(err, errSetupChanged) || remoteOutcome(err) != Confirmed {
					t.Fatalf("stale delivery: %v", err)
				}
				saved, err := cfg.Store.Load(ctx)
				if err != nil {
					t.Fatal(err)
				}
				status, _ := sender.Snapshot()
				if order == "newer retired" {
					if saved.RetiredDeliveryRevision != early.DeliveryRevision || status.EmailCodePending || status.PendingEmail.Address != "" {
						t.Fatal("late reply revived a retired delivery")
					}
				} else if scope == "profile" {
					if saved.PendingEmail != (PendingEmail{Address: address, Challenge: want}) || status.PendingEmail != saved.PendingEmail {
						t.Fatal("profile retained wrong address or delivery")
					}
				} else if saved.registrationChallenge() != want || status.registrationCodeID != want.ID {
					t.Fatal("registration kept the wrong delivery")
				}
			})
		}
	}
}

func TestUnsavedProfileDeliveryRetiresOlderDeliveries(t *testing.T) {
	cfg, issued := accountFixture(t)
	ctx := t.Context()
	disk := &MemoryStore{record: cachedRecord(issued)}
	cfg.Store = fullAccountStore{disk}
	pending := PendingEmail{Address: "new@example.test", Challenge: Challenge{Mode: emailChallenge, ID: "unsaved", DeliveryRevision: 4, ExpiresAt: uint64(cfg.Now().Unix()) + 60}}
	cfg.Client = clientFunc(func(*http.Request) (*http.Response, error) {
		return accountReply(t, http.StatusOK, pending), nil
	})
	service := testService(t, cfg)
	before, _ := service.Snapshot()
	err := service.RequestProfileEmail(ctx, before.Account, pending.Address)
	if !errors.Is(err, syscall.ENOSPC) {
		t.Fatal(err)
	}
	failed, _ := service.Snapshot()
	receipt := ResolveCommandFailure(err, failed)
	if failed.PendingEmail != (PendingEmail{}) || receipt.Recovery != RequestEmailCode {
		t.Fatalf("unsaved profile delivery should require resend: pending=%+v receipt=%+v", failed.PendingEmail, receipt)
	}

	reload := func(profile Profile, stored, want PendingEmail) Snapshot {
		t.Helper()
		if _, err := disk.Update(ctx, func(r Record) (Record, error) {
			r.Profile, r.PendingEmail = profile, stored
			return r, nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := service.ReloadSelection(ctx); err != nil {
			t.Fatal(err)
		}
		status, _ := service.Snapshot()
		if status.PendingEmail != want {
			t.Fatalf("profile revision %d: pending %q, want %q", profile.Revision, status.PendingEmail.Challenge.ID, want.Challenge.ID)
		}
		return status
	}
	older := pending
	older.Challenge.ID, older.Challenge.DeliveryRevision = "earlier", 3
	reload(Profile{Revision: 1}, older, PendingEmail{})
	newer := pending
	newer.Challenge.ID, newer.Challenge.DeliveryRevision = "later", 5
	after := reload(Profile{Revision: 2, Email: "other@example.test"}, newer, newer)
	if got := receipt.FollowUp(after); got.Recovery != "" {
		t.Fatalf("newer delivery kept obsolete resend advice: %+v", got)
	}
}

func TestDeliveryRevisionIsBoundToItsOriginalSetup(t *testing.T) {
	cfg, issued := accountFixture(t)
	ctx := t.Context()
	original := Challenge{ID: "original", Mode: emailChallenge, DeliveryRevision: 5, ExpiresAt: uint64(cfg.Now().Unix()) + 120}
	cfg.Store = &MemoryStore{record: Record{SetupSecret: issued.Secret, Proof: &Proof{Challenge: original}}}
	reply := original
	reply.ID = "different"
	cfg.Client = clientFunc(func(*http.Request) (*http.Response, error) {
		if reply.DeliveryRevision > original.DeliveryRevision {
			if _, err := cfg.Store.Update(ctx, func(Record) (Record, error) { return Record{SetupSecret: "other-setup"}, nil }); err != nil {
				t.Fatal(err)
			}
		}
		return accountReply(t, http.StatusOK, reply), nil
	})
	sender := testService(t, cfg)
	for _, revision := range []uint64{0, 4, 5} {
		reply.DeliveryRevision = revision
		_, err := sender.RequestEmail(ctx, "new@example.test")
		status, _ := sender.Snapshot()
		if remoteOutcome(err) != Unconfirmed || status.registrationCodeID != original.ID {
			t.Fatalf("invalid revision %d displaced current code: %v", revision, err)
		}
	}
	reply.DeliveryRevision = original.DeliveryRevision + 1
	_, err := sender.RequestEmail(ctx, "new@example.test")
	status, _ := sender.Snapshot()
	if !errors.Is(err, ErrSuperseded) || remoteOutcome(err) != Confirmed || status.EmailCodePending {
		t.Fatalf("late delivery crossed setup identities: %v", err)
	}
}
