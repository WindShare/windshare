package account

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/windshare/windshare/core/serviceauthority"
)

func TestRegistrationSkipsLookupOnlyForExplicitJSONRejection(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  int
		kind    string
		outcome RemoteOutcome
		calls   int
	}{
		{"edge rejection", http.StatusUnsupportedMediaType, "json_required", Rejected, 1},
		{"unrecognized refusal", http.StatusUnsupportedMediaType, "unknown", Unconfirmed, 2},
		{"wrong status", http.StatusBadGateway, "json_required", Unconfirmed, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, issued := accountFixture(t)
			cfg.Store = &MemoryStore{record: Record{SetupSecret: issued.Secret}}
			calls := 0
			cfg.Client = clientFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				if r.URL.Path == ticketPath {
					return nil, context.DeadlineExceeded
				}
				return accountReply(t, tc.status, fault{Kind: tc.kind}), nil
			})
			err := testService(t, cfg).Register(t.Context())
			failure := DescribeFailure(err)
			if calls != tc.calls || remoteOutcome(err) != tc.outcome ||
				failure.Code != FailureServiceResponse || failure.HTTPStatus != tc.status {
				t.Fatalf("requests=%d, outcome=%s, failure=%+v", calls, remoteOutcome(err), failure)
			}
		})
	}
}

func TestExplicitRegistrationChecksUncertainIssuanceOnce(t *testing.T) {
	for _, mode := range []string{"automatic", "work", "passive", "unresolved", "save failed"} {
		t.Run(mode, func(t *testing.T) {
			cfg, issued := accountFixture(t)
			start := Record{SetupSecret: issued.Secret}
			if mode == "work" {
				start.Registration = &RegistrationStep{Challenge: Challenge{Mode: workChallenge, ID: "work", Bits: 4, ExpiresAt: uint64(cfg.Now().Unix()) + 120}}
			}
			store := &toggleWriteStore{Store: &MemoryStore{record: start}}
			cfg.Store = store
			calls := 0
			cfg.Client = clientFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				if calls == 1 && r.URL.Path == "/v1/accounts" {
					return nil, context.DeadlineExceeded
				}
				if calls != 2 || r.URL.Path != ticketPath || r.Header.Get("Authorization") != "Bearer "+issued.Secret {
					t.Fatal("unexpected request or replay")
				}
				if mode == "unresolved" {
					return nil, errors.New("lookup failed")
				}
				store.full = mode == "save failed"
				return accountReply(t, http.StatusOK, issued), nil
			})
			s := testService(t, cfg)
			if mode == "passive" {
				if _, err := s.RefreshOnce(t.Context()); calls != 1 || remoteOutcome(err) != Unconfirmed {
					t.Fatalf("passive waited for lookup: %v", err)
				}
				return
			}
			err := s.Register(t.Context())
			status, _ := s.Snapshot()
			if calls != 2 {
				t.Fatalf("requests=%d", calls)
			}
			switch mode {
			case "unresolved":
				if !errors.Is(err, context.DeadlineExceeded) || status.Recovery != CheckRegistration || ResolveCommandFailure(err, status).Recovery != CheckRegistration {
					t.Fatal("lost original outcome")
				}
			case "save failed":
				if remoteOutcome(err) != Confirmed || status.Recovery != ResumeRegistration {
					t.Fatalf("lost issued account: %v %s", err, status.Recovery)
				}
			default:
				if err != nil || status.State != Ready || status.Account == "" {
					t.Fatal("issuance not reconciled", err)
				}
			}
		})
	}
}

func TestProfileLookupDenialSurvivesCachedTicket(t *testing.T) {
	for _, reason := range []string{denialCredentialRevoked, denialAccountBlocked} {
		cfg, issued := accountFixture(t)
		cfg.Store = &MemoryStore{record: cachedRecord(issued)}
		calls := 0
		cfg.Client = clientFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			if r.URL.Path == "/v1/accounts/profile/nickname" {
				return nil, context.DeadlineExceeded
			}
			return accountReply(t, http.StatusForbidden, fault{Kind: "denied", Reason: reason}), nil
		})
		s := testService(t, cfg)
		snap, _ := s.Snapshot()
		err := s.SetNickname(t.Context(), snap.Account, "New")
		after, _ := s.Snapshot()
		if calls != 2 || remoteOutcome(err) != Unconfirmed || !errors.Is(err, context.DeadlineExceeded) || after.State != Denied || after.Failure.Code != denialCode(reason) {
			t.Fatalf("edit=%v status=%s reason=%s calls=%d", err, after.State, after.Failure.Code, calls)
		}
		share := s.NewShareAuthorization(t.Context())
		auth := (&Source{share: share, address: "primary"}).ReserveRegistrationAuthorization()
		share.Close()
		if auth.State != serviceauthority.AdmissionDenied || auth.Bearer != "" {
			t.Fatal("reused a refused cached ticket")
		}
	}
}
