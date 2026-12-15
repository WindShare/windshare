package account

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/core/serviceauthority"
)

func TestProfileAuthorizationAndEditHaveIndependentOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name      string
		operation Operation
		outcome   RemoteOutcome
		reason    string
		recovery  RecoveryAction
	}{
		{"nickname refused", CommandNickname, Rejected, denialCredentialRevoked, SignInAgain},
		{"delivery refused", CommandRequestProfileEmail, Rejected, denialAccountBlocked, CheckDevice},
		{"verification refused", CommandConfirmProfileEmail, Rejected, denialCredentialRevoked, SignInAgain},
		{"nickname unresolved", CommandNickname, Unconfirmed, denialAccountBlocked, CheckDevice},
		{"verification unresolved", CommandConfirmProfileEmail, Unconfirmed, denialCredentialRevoked, SignInAgain},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, issued := accountFixture(t)
			record := cachedRecord(issued)
			record.Credential.Username = "alice"
			record.PendingEmail = PendingEmail{Address: "new@example.test", Challenge: Challenge{ID: "delivery", Mode: emailChallenge, DeliveryRevision: 1, ExpiresAt: uint64(cfg.Now().Unix()) + 60}}
			cfg.Store = &MemoryStore{record: record}
			var edits, lookups int
			cfg.Client = clientFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path == ticketPath {
					lookups++
					requireTicketCheck(t, req, issued.Secret)
				} else {
					edits++
					if tc.outcome == Unconfirmed {
						return nil, context.DeadlineExceeded
					}
				}
				return accountReply(t, http.StatusForbidden, fault{Kind: "denied", Reason: tc.reason}), nil
			})
			s := testService(t, cfg)
			before, _ := s.Snapshot()
			var err error
			switch tc.operation {
			case CommandNickname:
				err = s.SetNickname(t.Context(), before.Account, "New")
			case CommandConfirmProfileEmail:
				err = s.ConfirmProfileEmail(t.Context(), before.Account, "delivery", "code")
			case CommandRequestProfileEmail:
				err = s.RequestProfileEmail(t.Context(), before.Account, "other@example.test")
			}
			after, _ := s.Snapshot()
			receipt := ResolveCommandFailure(err, after)
			if edits != 1 || tc.outcome == Unconfirmed && (lookups != 1 || !errors.Is(err, context.DeadlineExceeded)) || tc.outcome == Rejected && lookups != 0 {
				t.Fatalf("edits=%d lookups=%d err=%v", edits, lookups, err)
			}
			if receipt.Attempt != (Attempt{tc.operation, tc.outcome}) || receipt.Effect != "" || receipt.Code != denialCode(tc.reason) || receipt.Recovery != tc.recovery {
				t.Fatalf("wrong operation or recovery: %+v", receipt)
			}
			saved, loadErr := cfg.Store.Load(t.Context())
			if loadErr != nil || saved.Denial != tc.reason || saved.PendingEmail != record.PendingEmail || after.State != Denied || after.Profile != before.Profile {
				t.Fatalf("load=%v denial=%q state=%s", loadErr, saved.Denial, after.State)
			}
			restarted := testService(t, cfg)
			share := restarted.NewShareAuthorization(t.Context())
			defer share.Close()
			auth := (&Source{share: share, address: "primary"}).ReserveRegistrationAuthorization()
			if auth.State != serviceauthority.AdmissionDenied || auth.Bearer != "" || auth.Anonymous {
				t.Fatal("lost the refusal on restart")
			}
		})
	}
}

func TestInconclusiveProfileCheckKeepsCachedAccess(t *testing.T) {
	for _, name := range []string{"timeout", "unexpected status", "invalid ticket"} {
		t.Run(name, func(t *testing.T) {
			cfg, issued := accountFixture(t)
			cfg.Store = &MemoryStore{record: cachedRecord(issued)}
			var calls int
			cfg.Client = clientFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				if req.URL.Path == ticketPath {
					switch name {
					case "unexpected status":
						return accountReply(t, http.StatusServiceUnavailable, fault{Kind: "denied", Reason: denialCredentialRevoked}), nil
					case "invalid ticket":
						reply := issued
						reply.Profile = Profile{Revision: 1, Nickname: Nickname{Value: "New"}}
						reply.Ticket = "invalid"
						return accountReply(t, http.StatusOK, reply), nil
					}
				}
				return nil, context.DeadlineExceeded
			})
			s := testService(t, cfg)
			before, _ := s.Snapshot()
			err := s.SetNickname(t.Context(), before.Account, "New")
			after, _ := s.Snapshot()
			expected := before
			expected.ProfileReview.Nickname = true
			if calls != 2 || !expected.Equal(after) || remoteOutcome(err) != Unconfirmed || ResolveCommandFailure(err, after).Recovery != CheckChange {
				t.Fatalf("inconclusive lookup changed access: state=%s calls=%d err=%v", after.State, calls, err)
			}
			share := s.NewShareAuthorization(t.Context())
			defer share.Close()
			requireBearer(t, &Source{share: share, address: "primary"}, issued.Ticket)
		})
	}
}

func TestProfileBusinessRefusalDoesNotDenyAccess(t *testing.T) {
	cfg, issued := accountFixture(t)
	cfg.Store = &MemoryStore{record: cachedRecord(issued)}
	cfg.Client = clientFunc(func(*http.Request) (*http.Response, error) {
		return accountReply(t, http.StatusForbidden, fault{Kind: "denied", Reason: "email_taken"}), nil
	})
	s := testService(t, cfg)
	before, _ := s.Snapshot()
	err := s.RequestProfileEmail(t.Context(), before.Account, "taken@example.test")
	after, _ := s.Snapshot()
	if DescribeFailure(err).Code != FailureEmailTaken || !after.Equal(before) {
		t.Fatal("mailbox conflict changed account authorization")
	}
}

func TestProfileDenialFollowsTheOriginalDevice(t *testing.T) {
	for _, name := range []string{"switched", "disk full"} {
		t.Run(name, func(t *testing.T) {
			cfg, issued := accountFixture(t)
			next := otherAccount(t, cfg, issued)
			store := &toggleWriteStore{Store: &MemoryStore{record: cachedRecord(issued)}}
			cfg.Store = store
			cfg.Client = clientFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path != ticketPath {
					return nil, context.DeadlineExceeded
				}
				if name == "switched" {
					if _, err := store.Update(t.Context(), func(Record) (Record, error) { return cachedRecord(next), nil }); err != nil {
						t.Fatal(err)
					}
				} else {
					store.full = true
				}
				return accountReply(t, http.StatusForbidden, fault{Kind: "denied", Reason: denialCredentialRevoked}), nil
			})
			s := testService(t, cfg)
			before, _ := s.Snapshot()
			old := s.NewShareAuthorization(t.Context())
			defer old.Close()
			err := s.SetNickname(t.Context(), before.Account, "New")
			if err := s.ReloadSelection(t.Context()); err != nil {
				t.Fatal(err)
			}
			after, _ := s.Snapshot()
			receipt := ResolveCommandFailure(err, after)
			if receipt.Attempt.Outcome != Unconfirmed || !errors.Is(err, context.DeadlineExceeded) {
				t.Fatal("lost original result")
			}
			if got := (&Source{share: old, address: "primary"}).ReserveRegistrationAuthorization(); got.State != serviceauthority.AdmissionDenied {
				t.Fatal("retained device missed revocation")
			}
			fresh := s.NewShareAuthorization(t.Context())
			defer fresh.Close()
			source := &Source{share: fresh, address: "primary"}
			if name == "switched" {
				if after.State != Ready || !receipt.SelectionChanged || receipt.Recovery != CheckAccount {
					t.Fatalf("denied another account: %s %+v", after.State, receipt)
				}
				requireBearer(t, source, next.Ticket)
			} else if after.State != Denied || receipt.Recovery != SignInIfConfigured || receipt.Storage.Kind != StorageFull || source.ReserveRegistrationAuthorization().State != serviceauthority.AdmissionDenied {
				t.Fatalf("write failure hid revocation: %s %+v", after.State, receipt)
			}
		})
	}
}

func TestProfileCheckRestoresOnlyReversibleAccess(t *testing.T) {
	for _, reason := range []string{denialAccountBlocked, denialCredentialRevoked} {
		t.Run(reason, func(t *testing.T) {
			cfg, issued := accountFixture(t)
			record := cachedRecord(issued)
			record.Denial = reason
			cfg.Store = &MemoryStore{record: record}
			cfg.Client = clientFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path != ticketPath {
					return nil, context.DeadlineExceeded
				}
				return accountReply(t, http.StatusOK, issued), nil
			})
			s := testService(t, cfg)
			before, _ := s.Snapshot()
			err := s.SetNickname(t.Context(), before.Account, "New")
			after, _ := s.Snapshot()
			if remoteOutcome(err) != Unconfirmed || (reason == denialAccountBlocked && after.State != Ready) || (reason == denialCredentialRevoked && after.State != Denied) {
				t.Fatalf("edit=%v state=%s", err, after.State)
			}
		})
	}
}

func TestLateProfileBlockDoesNotReplaceDeviceRevocation(t *testing.T) {
	cfg, issued := accountFixture(t)
	cfg.Store = &MemoryStore{record: cachedRecord(issued)}
	cfg.Client = clientFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != ticketPath {
			return nil, context.DeadlineExceeded
		}
		_, err := cfg.Store.Update(t.Context(), func(current Record) (Record, error) {
			current.Denial = denialCredentialRevoked
			return current, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return accountReply(t, http.StatusForbidden, fault{Kind: "denied", Reason: denialAccountBlocked}), nil
	})
	s := testService(t, cfg)
	before, _ := s.Snapshot()
	err := s.SetNickname(t.Context(), before.Account, "New")
	after, _ := s.Snapshot()
	saved, loadErr := cfg.Store.Load(t.Context())
	if loadErr != nil || saved.Denial != denialCredentialRevoked || after.Failure.Code != FailureCredentialRevoked ||
		!after.RetryAt.IsZero() || remoteOutcome(err) != Unconfirmed {
		t.Fatalf("stale block displaced revocation: saved=%q current=%s retry=%s", saved.Denial, after.Failure.Code, after.RetryAt)
	}
}

func TestConcurrentShareHonorsProfileBlockBackoff(t *testing.T) {
	cfg, issued := accountFixture(t)
	other := cachedRecord(otherAccount(t, cfg, issued))
	synctest.Test(t, func(t *testing.T) {
		now, start := cfg.Now(), time.Now()
		cfg.Now = func() time.Time { return now.Add(time.Since(start)) }
		record := cachedRecord(issued)
		record.Ticket = ""
		cfg.Store = &MemoryStore{record: record}
		var calls atomic.Int32
		var share *ShareAuthorization
		var s *Service
		cfg.Client = clientFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path != ticketPath {
				share = s.NewShareAuthorization(t.Context())
				share.Source("primary")
				return nil, context.DeadlineExceeded
			}
			if calls.Add(1) == 1 {
				return accountReply(t, http.StatusForbidden, fault{Kind: "denied", Reason: denialAccountBlocked}), nil
			}
			return accountReply(t, http.StatusOK, issued), nil
		})
		s = testService(t, cfg)
		before, _ := s.Snapshot()
		err := s.SetNickname(t.Context(), before.Account, "New")
		defer share.Close()
		synctest.Wait()
		after, _ := s.Snapshot()
		if remoteOutcome(err) != Unconfirmed || after.State != Denied || calls.Load() != 1 {
			t.Fatalf("immediate retry: err=%v state=%s reads=%d", err, after.State, calls.Load())
		}
		// A retained share can finish an unrelated renewal during backoff.
		s.mu.Lock()
		s.rememberDenialLocked(other, denialCredentialRevoked)
		s.mu.Unlock()
		time.Sleep(MaximumRetry - time.Second)
		synctest.Wait()
		if calls.Load() != 1 {
			t.Fatal("another device's refusal bypassed the current account's backoff")
		}
		time.Sleep(time.Second)
		synctest.Wait()
		recovered, _ := s.Snapshot()
		if calls.Load() != 2 || recovered.State != Ready {
			t.Fatalf("failed to recover: state=%s reads=%d", recovered.State, calls.Load())
		}
	})
}
