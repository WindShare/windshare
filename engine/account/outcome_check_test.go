package account

import (
	"context"
	"errors"
	"io"
	"net/http"
	"testing"
	"testing/synctest"
	"time"
)

func requireTicketRequest(t *testing.T, req *http.Request, secret string) {
	t.Helper()
	body, err := io.ReadAll(req.Body)
	if err != nil || req.URL.Path != ticketPath || string(body) != "{}" ||
		req.Header.Get("Authorization") != "Bearer "+secret {
		t.Fatal("expected only a ticket lookup for the original identity")
	}
}

func requireTicketCheck(t *testing.T, req *http.Request, secret string) {
	t.Helper()
	requireTicketRequest(t, req, secret)
	deadline, ok := req.Context().Deadline()
	if !ok || time.Until(deadline) > outcomeCheckTimeout {
		t.Fatal("lookup exceeded the check budget")
	}
}

func TestVerificationChecksLostIssuanceWithoutReplayingCode(t *testing.T) {
	for _, name := range []string{"issued", "storage_full", "not_yet_issued", "invalid_ticket", "switched", "cancelled"} {
		t.Run(name, func(t *testing.T) {
			config, issued := accountFixture(t)
			challenge := Challenge{ID: "delivery", Mode: emailChallenge, DeliveryRevision: 1, ExpiresAt: uint64(config.Now().Unix()) + 60}
			setup := Record{SetupSecret: issued.Secret, Registration: &RegistrationStep{Challenge: challenge}}
			store := &toggleWriteStore{Store: &MemoryStore{record: setup}, full: name == "storage_full"}
			config.Store = store
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			calls := 0
			config.Client = clientFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				if calls == 1 {
					if req.URL.Path != "/v1/accounts" {
						t.Fatal("missing registration attempt")
					}
					if name == "cancelled" {
						cancel()
					}
					return nil, context.DeadlineExceeded
				}
				requireTicketCheck(t, req, setup.SetupSecret)
				switch name {
				case "not_yet_issued":
					return accountReply(t, http.StatusForbidden, fault{Kind: "denied", Reason: denialCredentials}), nil
				case "invalid_ticket":
					issued.Ticket = "invalid"
				case "switched":
					replacement := cachedRecord(otherAccount(t, config, issued))
					if _, err := store.Update(ctx, func(Record) (Record, error) { return replacement, nil }); err != nil {
						t.Fatal(err)
					}
				}
				issued.Secret = ""
				return accountReply(t, http.StatusOK, issued), nil
			})
			s := testService(t, config)
			err := s.VerifyLatestEmailCode(ctx, "code")
			status, _ := s.Snapshot()
			receipt := ResolveCommandFailure(err, status)
			saved, loadErr := store.Load(t.Context())
			if loadErr != nil || (name == "cancelled" && calls != 1) || (name != "cancelled" && calls != 2) {
				t.Fatalf("load=%v requests=%d", loadErr, calls)
			}
			switch name {
			case "issued":
				if err != nil || status.State != Ready || saved.Credential == nil || saved.Credential.Secret != setup.SetupSecret ||
					saved.SetupSecret != "" || saved.Registration != nil {
					t.Fatalf("issuance not recovered: %v, state=%s", err, status.State)
				}
			case "storage_full":
				if receipt.Attempt != (Attempt{CommandVerify, Confirmed}) || receipt.Recovery != ResumeRegistration ||
					receipt.Storage.Kind != StorageFull || status.EmailCodePending || status.Recovery != ResumeRegistration {
					t.Fatalf("lost confirmed issuance: %+v", receipt)
				}
			case "switched":
				if !receipt.SelectionChanged || receipt.Recovery != CheckAccount || receipt.Attempt.Outcome != Confirmed ||
					saved.Credential == nil || saved.Credential.Account == issued.Account {
					t.Fatalf("lookup replaced a later selection: %+v", receipt)
				}
			default:
				if !errors.Is(err, context.DeadlineExceeded) || receipt.Attempt != (Attempt{CommandVerify, Unconfirmed}) ||
					receipt.Recovery != CheckRegistration || status.Recovery != CheckRegistration || !status.EmailCodePending || saved.Denial != "" ||
					saved.SetupSecret != setup.SetupSecret || saved.Registration == nil || *saved.Registration != *setup.Registration {
					t.Fatalf("lookup displaced the original result or proof: %+v", receipt)
				}
			}
		})
	}
}

func TestLostRevocationChecksOnlyTheOriginalDevice(t *testing.T) {
	for _, name := range []string{"revoked", "storage_full", "live", "blocked", "unknown", "other_device"} {
		t.Run(name, func(t *testing.T) {
			config, issued := accountFixture(t)
			store := &toggleWriteStore{Store: &MemoryStore{record: cachedRecord(issued)}, full: name == "storage_full"}
			config.Store = store
			calls := 0
			config.Client = clientFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				if calls == 1 {
					if req.URL.Path != "/v1/accounts/credentials/revoke" {
						t.Fatal("missing revocation attempt")
					}
					return nil, context.DeadlineExceeded
				}
				requireTicketCheck(t, req, issued.Secret)
				reason := denialCredentialRevoked
				switch name {
				case "live":
					return accountReply(t, http.StatusOK, issued), nil
				case "blocked":
					reason = denialAccountBlocked
				case "unknown":
					reason = denialCredentials
				}
				return accountReply(t, http.StatusForbidden, fault{Kind: "denied", Reason: reason}), nil
			})
			target := issued.Credential
			if name == "other_device" {
				target[0] ^= 1
			}
			s := testService(t, config)
			before, _ := s.Snapshot()
			err := s.RevokeCredential(t.Context(), before.Account, target)
			after, _ := s.Snapshot()
			receipt := ResolveCommandFailure(err, after)
			saved, loadErr := store.Load(t.Context())
			if loadErr != nil || (name == "other_device" && calls != 1) || (name != "other_device" && calls != 2) {
				t.Fatalf("load=%v requests=%d", loadErr, calls)
			}
			switch name {
			case "revoked":
				if err != nil || saved.Denial != denialCredentialRevoked || after.State != Denied {
					t.Fatalf("did not apply confirmed revocation: %v, state=%s", err, after.State)
				}
			case "storage_full":
				if receipt.Attempt != (Attempt{CommandRevokeCurrent, Confirmed}) || receipt.Storage.Kind != StorageFull ||
					receipt.Recovery != "" || after.State != Denied {
					t.Fatalf("lost in-memory revocation: %+v", receipt)
				}
			case "blocked", "unknown":
				reason, recovery := denialAccountBlocked, CheckDevice
				if name == "unknown" {
					reason, recovery = denialCredentials, SignInIfConfigured
				}
				if !errors.Is(err, context.DeadlineExceeded) || receipt.Attempt != (Attempt{CommandRevokeCurrent, Unconfirmed}) ||
					receipt.Recovery != recovery || after.State != Denied || saved.Denial != reason || receipt.Code != denialCode(reason) {
					t.Fatalf("access refusal settled or displaced the lost revocation: %+v", receipt)
				}
			default:
				want := CheckDevice
				if name == "other_device" {
					want = RetryRevocation
				}
				if !errors.Is(err, context.DeadlineExceeded) || receipt.Attempt.Outcome != Unconfirmed ||
					receipt.Recovery != want || !before.Equal(after) || saved.Denial != "" {
					t.Fatalf("inconclusive result changed the account or advice: %+v", receipt)
				}
			}
		})
	}
}

func TestOutcomeCheckStopsAfterOneShortLookup(t *testing.T) {
	config, issued := accountFixture(t)
	synctest.Test(t, func(t *testing.T) {
		config.Store = &MemoryStore{record: cachedRecord(issued)}
		calls := 0
		var s *Service
		config.Client = clientFunc(func(req *http.Request) (*http.Response, error) {
			calls++
			if calls == 2 {
				requireTicketCheck(t, req, issued.Secret)
				// Neither an official-only plan nor a mixed plan should wait for
				// the profile check that holds the command lock.
				direct := s.NewShareAuthorization(t.Context())
				defer direct.Close()
				requireBearer(t, direct.Source("primary"), issued.Ticket)

				share := s.PrepareShareAuthorization(t.Context())
				defer share.Close()
				primary := share.Source("primary")
				backup := share.Source("backup")
				synctest.Wait()
				requireBearer(t, primary, issued.Ticket)
				requireBearer(t, backup, issued.Ticket)
			}
			<-req.Context().Done()
			return nil, req.Context().Err()
		})
		s = testService(t, config)
		before, _ := s.Snapshot()
		start := time.Now()
		err := s.SetNickname(t.Context(), before.Account, "Wind")
		if elapsed := time.Since(start); calls != 2 || elapsed != RequestTimeout+outcomeCheckTimeout ||
			outcomeCheckTimeout >= RequestTimeout || remoteOutcome(err) != Unconfirmed {
			t.Fatalf("attempt took %v with %d calls: %v", elapsed, calls, err)
		}
	})
}

func TestPendingRegistrationCheckFollowsOnlyTheSubmittedDelivery(t *testing.T) {
	for _, replace := range []bool{false, true} {
		config, issued := accountFixture(t)
		ctx := t.Context()
		challenge := Challenge{ID: "original", Mode: emailChallenge, DeliveryRevision: 1, ExpiresAt: uint64(config.Now().Unix()) + 60}
		store := &MemoryStore{record: Record{SetupSecret: issued.Secret, Registration: &RegistrationStep{Challenge: challenge}}}
		config.Store = store
		calls := 0
		config.Client = clientFunc(func(req *http.Request) (*http.Response, error) {
			calls++
			if calls == 1 {
				return nil, context.DeadlineExceeded
			}
			if req.URL.Path != ticketPath {
				t.Fatal("registration check resubmitted a code")
			}
			if calls <= 3 {
				return nil, context.DeadlineExceeded
			}
			return accountReply(t, http.StatusForbidden, fault{Kind: "denied", Reason: denialCredentials}), nil
		})
		service := testService(t, config)
		_ = service.VerifyLatestEmailCode(ctx, "code")
		_ = service.ResumeRegistration(ctx)
		if err := service.ReloadSelection(ctx); err != nil {
			t.Fatal(err)
		}
		if status, _ := service.Snapshot(); status.Recovery != CheckRegistration || calls != 3 {
			t.Fatalf("lost pending lookup: advice=%s calls=%d", status.Recovery, calls)
		}
		if replace {
			challenge.ID = "replacement"
			challenge.DeliveryRevision++
			if _, err := store.Update(ctx, func(r Record) (Record, error) {
				r.Registration = &RegistrationStep{Challenge: challenge}
				return r, nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := service.ReloadSelection(ctx); err != nil || calls != 3 {
				t.Fatalf("refresh after replacement: %v calls=%d", err, calls)
			}
		} else if err := service.ResumeRegistration(ctx); !errors.Is(err, errSetupChanged) || calls != 4 {
			t.Fatalf("lookup before issuance: %v calls=%d", err, calls)
		}
		if status, _ := service.Snapshot(); status.Recovery != EnterEmailCode || status.registrationCodeID != challenge.ID {
			t.Fatalf("stale lookup displaced the current prompt: advice=%s", status.Recovery)
		}
	}
}
