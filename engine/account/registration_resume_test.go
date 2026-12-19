package account

import (
	"errors"
	"net/http"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestContinueIssuedRegistrationAfterRestart(t *testing.T) {
	for _, tc := range []struct {
		name          string
		expired, full bool
		action        Operation
		requests      []string
	}{
		{"request with old delivery", false, false, CommandEmail, []string{"/v1/accounts/email", ticketPath}},
		{"request after expiry", true, false, CommandEmail, []string{"/v1/accounts/email", ticketPath}},
		{"storage still full", true, true, CommandEmail, []string{"/v1/accounts/email", ticketPath}},
		{"continue with old delivery", false, false, CommandRegister, []string{ticketPath}},
		{"continue after expiry", true, false, CommandRegister, []string{"/v1/accounts"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			cfg, issued := accountFixture(t)
			now := cfg.Now()
			original := Record{SetupSecret: issued.Secret}
			delivery := Challenge{ID: "delivered", Mode: emailChallenge, DeliveryRevision: 1, ExpiresAt: uint64(now.Unix()) + 10}
			disk := FileStore{Path: filepath.Join(t.TempDir(), "account.json")}
			if _, err := disk.Update(ctx, func(Record) (Record, error) { return original, nil }); err != nil {
				t.Fatal(err)
			}
			store := &toggleWriteStore{Store: disk}
			cfg.Store = store
			issued.Secret = ""
			issued.Profile.Email = "original@example.test"
			verified := false
			var paths []string
			cfg.Client = clientFunc(func(req *http.Request) (*http.Response, error) {
				paths = append(paths, req.URL.Path)
				switch req.URL.Path {
				case "/v1/accounts/email":
					if !verified {
						return accountReply(t, http.StatusOK, delivery), nil
					}
					return accountReply(t, http.StatusConflict, fault{Kind: "registration_issued"}), nil
				case ticketPath:
					requireTicketRequest(t, req, original.SetupSecret)
				case "/v1/accounts":
					verified = true
				default:
					t.Fatal("unexpected route", req.URL.Path)
				}
				return accountReply(t, http.StatusOK, issued), nil
			})
			s := testService(t, cfg)
			if op, err := s.RequestEmail(ctx, issued.Profile.Email); err != nil || op != CommandEmail {
				t.Fatal("original delivery", op, err)
			}
			store.full = true
			err := s.VerifyLatestEmailCode(ctx, "code")
			if remoteOutcome(err) != Confirmed || DescribeFailure(err).Storage.Kind != StorageFull {
				t.Fatal("missing initial save failure", err)
			}
			s.Close()
			store.full = tc.full
			if tc.expired {
				cfg.Now = func() time.Time { return now.Add(20 * time.Second) }
			}
			s = testService(t, cfg)
			if !slices.Equal(paths, []string{"/v1/accounts/email", "/v1/accounts"}) {
				t.Fatalf("unexpected requests before recovery: %v", paths)
			}
			paths = nil
			if tc.action == CommandEmail {
				var operation Operation
				operation, err = s.RequestEmail(ctx, "different@example.test")
				if operation != CommandResume {
					t.Fatalf("reported %s instead of recovering the original registration: %v", operation, err)
				}
			} else {
				err = s.Register(ctx)
			}
			if !slices.Equal(paths, tc.requests) {
				t.Fatalf("recovery requests = %v, want %v", paths, tc.requests)
			}
			if tc.full {
				snap, _ := s.Snapshot()
				receipt := ResolveCommandFailure(err, snap)
				if receipt.Attempt != (Attempt{CommandResume, Confirmed}) || receipt.Effect != AwaitingSave ||
					receipt.Storage.Kind != StorageFull || receipt.Recovery != ResumeRegistration ||
					snap.Recovery != ResumeRegistration || snap.EmailCodePending {
					t.Fatalf("lost issued credential on repeated failure: %+v, next=%s", receipt, snap.Recovery)
				}
				store.full = false
				err = s.ResumeRegistration(ctx)
				if !slices.Equal(paths, []string{"/v1/accounts/email", ticketPath, ticketPath}) {
					t.Fatalf("retry repeated delivery: %v", paths)
				}
			}
			snap, _ := s.Snapshot()
			stored, loadErr := disk.Load(ctx)
			if err != nil || loadErr != nil || snap.State != Ready || snap.Profile.Email != issued.Profile.Email ||
				stored.Credential == nil || stored.Credential.ID != issued.Credential ||
				stored.Credential.Secret != original.SetupSecret || stored.SetupSecret != "" || stored.Registration != nil {
				t.Fatalf("recovery failed: command=%v load=%v state=%s", err, loadErr, snap.State)
			}
		})
	}
}

func TestRegistrationEmailOnlyRecoversExplicitIssuance(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		fault  fault
		want   FailureCode
	}{
		{"invalid", http.StatusBadRequest, fault{Kind: "invalid"}, FailureInvalidInput},
		{"wrong status", http.StatusBadRequest, fault{Kind: "registration_issued"}, FailureServiceResponse},
		{"other conflict", http.StatusConflict, fault{Kind: "conflict"}, FailureServiceResponse},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, _ := accountFixture(t)
			calls := 0
			cfg.Client = clientFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				return accountReply(t, tc.status, tc.fault), nil
			})
			s := testService(t, cfg)
			op, err := s.RequestEmail(t.Context(), "new@example.test")
			if op != CommandEmail || DescribeFailure(err).Code != tc.want || calls != 1 {
				t.Fatalf("unexpected recovery: %s, %v, requests=%d", op, err, calls)
			}
		})
	}
}

func TestRegistrationEmailLookupFailures(t *testing.T) {
	for _, tc := range []struct {
		name   string
		reason string
		code   FailureCode
		next   RecoveryAction
	}{
		{"network", "", FailureUnreachable, CheckRegistration},
		{"blocked", denialAccountBlocked, FailureAccountBlocked, CheckRegistration},
		{"revoked", denialCredentialRevoked, FailureCredentialRevoked, SignInIfConfigured},
		{"not issued", denialCredentials, FailureSetupChanged, EnterEmailCode},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, issued := accountFixture(t)
			prompt := Challenge{Mode: emailChallenge, ID: "old", DeliveryRevision: 1, ExpiresAt: uint64(cfg.Now().Unix()) + 60}
			cfg.Store = &MemoryStore{record: Record{SetupSecret: issued.Secret, Registration: &RegistrationStep{Challenge: prompt}}}
			calls := 0
			cfg.Client = clientFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				if calls == 1 && req.URL.Path == "/v1/accounts/email" {
					return accountReply(t, http.StatusConflict, fault{Kind: "registration_issued"}), nil
				}
				if calls != 2 || req.URL.Path != ticketPath {
					t.Fatal("unexpected replay")
				}
				if tc.reason == "" {
					return nil, errors.New("offline")
				}
				return accountReply(t, http.StatusForbidden, fault{Kind: "denied", Reason: tc.reason}), nil
			})
			s := testService(t, cfg)
			_, err := s.RequestEmail(t.Context(), "other@example.test")
			status, _ := s.Snapshot()
			receipt := ResolveCommandFailure(err, status)
			if calls != 2 || receipt.Attempt.Operation != CommandResume || receipt.Code != tc.code ||
				receipt.Recovery != tc.next || status.Recovery != tc.next || status.Account != "" {
				t.Fatalf("receipt=%+v next=%s calls=%d", receipt, status.Recovery, calls)
			}
		})
	}
}

func TestRestoredDeliveryRemainsUsableUntilIssuance(t *testing.T) {
	for _, explicit := range []bool{false, true} {
		cfg, issued := accountFixture(t)
		ctx := t.Context()
		code := Challenge{ID: "live", Mode: emailChallenge, DeliveryRevision: 1, ExpiresAt: uint64(cfg.Now().Unix()) + 120}
		cfg.Store = &MemoryStore{record: Record{SetupSecret: issued.Secret, Registration: &RegistrationStep{Challenge: code}}}
		var paths []string
		cfg.Client = clientFunc(func(req *http.Request) (*http.Response, error) {
			paths = append(paths, req.URL.Path)
			if req.URL.Path == ticketPath {
				return accountReply(t, http.StatusForbidden, fault{Kind: "denied", Reason: denialCredentials}), nil
			}
			return accountReply(t, http.StatusOK, issued), nil
		})
		s := testService(t, cfg)
		if outcome, err := s.RefreshOnce(ctx); err != nil || outcome != RefreshNeedsEmailCode || len(paths) != 0 {
			t.Fatalf("passive discovery disturbed delivery: %v %v %v", outcome, err, paths)
		}
		want := []string{"/v1/accounts"}
		if explicit {
			for range 2 {
				if err := s.Register(ctx); err != nil {
					t.Fatal(err)
				}
			}
			want = []string{ticketPath, "/v1/accounts"}
		}
		snap, _ := s.Snapshot()
		if snap.Recovery != EnterEmailCode || snap.RegistrationCodeRevision != code.DeliveryRevision {
			t.Fatal("lost the original delivery")
		}
		if err := s.VerifyLatestEmailCode(ctx, "code"); err != nil || !slices.Equal(paths, want) {
			t.Fatalf("verify: %v, requests=%v want %v", err, paths, want)
		}
	}
}

func TestRegistrationEmailRecoveryCannotReplaceAnotherSelection(t *testing.T) {
	cfg, issued := accountFixture(t)
	ctx := t.Context()
	other := cachedRecord(otherAccount(t, cfg, issued))
	cfg.Store = &MemoryStore{record: Record{SetupSecret: issued.Secret}}
	cfg.Client = clientFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/v1/accounts/email":
			return accountReply(t, http.StatusConflict, fault{Kind: "registration_issued"}), nil
		case ticketPath:
			if _, err := cfg.Store.Update(ctx, func(Record) (Record, error) { return other, nil }); err != nil {
				t.Fatal(err)
			}
			return accountReply(t, http.StatusOK, issued), nil
		default:
			t.Fatal("unexpected replay", req.URL.Path)
			return nil, nil
		}
	})
	s := testService(t, cfg)
	_, err := s.RequestEmail(ctx, "different@example.test")
	status, _ := s.Snapshot()
	receipt := ResolveCommandFailure(err, status)
	saved, loadErr := cfg.Store.Load(ctx)
	if loadErr != nil || !saved.sameDevice(other) || !receipt.SelectionChanged || receipt.Recovery != CheckAccount || status.Account != other.selectionKey().account {
		t.Fatalf("late recovery changed account: %v %+v", loadErr, receipt)
	}
}
