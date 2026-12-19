package account

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"slices"
	"testing"

	"github.com/windshare/windshare/core/diagnostics"
)

func TestRegistrationRetriesKeepTheOriginalVerificationTrace(t *testing.T) {
	cfg, issued := accountFixture(t)
	stream, err := diagnostics.NewStream(64, nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Diagnostics = stream.Sink()
	const code, address = "private-code", "private@example.test"
	delivery := Challenge{ID: "private-delivery", Mode: emailChallenge, DeliveryRevision: 1, ExpiresAt: uint64(cfg.Now().Unix()) + 120}
	setup := Record{Issuer: base64.RawURLEncoding.EncodeToString(cfg.Root[:]), SetupSecret: issued.Secret, Registration: &RegistrationStep{Challenge: delivery}}
	store := &toggleWriteStore{Store: &MemoryStore{record: setup}, full: true}
	cfg.Store = store
	var paths []string
	var ticketAvailable bool
	cfg.Client = clientFunc(func(req *http.Request) (*http.Response, error) {
		paths = append(paths, req.URL.Path)
		switch req.URL.Path {
		case "/v1/accounts":
			return nil, context.DeadlineExceeded
		case registrationEmailPath:
			return accountReply(t, http.StatusConflict, fault{Kind: "registration_issued"}), nil
		default:
			requireTicketRequest(t, req, setup.SetupSecret)
			if !ticketAvailable {
				return nil, context.DeadlineExceeded
			}
			return accountReply(t, http.StatusOK, issued), nil
		}
	})
	s := testService(t, cfg)
	ctx := t.Context()
	if err := s.VerifyEmailCodeForDelivery(WithOperationID(ctx, "verify"), delivery.DeliveryRevision, code); remoteOutcome(err) != Unconfirmed {
		t.Fatal("expected an inconclusive verification", err)
	}
	if result, err := s.RefreshOnce(WithOperationID(ctx, "cached")); err != nil || result != RefreshNeedsEmailCode {
		t.Fatal("refresh disturbed the cached delivery", result, err)
	}
	ticketAvailable = true
	if err := s.Register(WithOperationID(ctx, "check")); DescribeFailure(err).Storage.Kind != StorageFull {
		t.Fatal("expected failed save after checking the delivery", err)
	}
	if op, err := s.RequestEmail(WithOperationID(ctx, "resend"), address); op != CommandResume || DescribeFailure(err).Storage.Kind != StorageFull {
		t.Fatal("expected another failed save instead of new mail", op, err)
	}
	store.full = false
	if err := s.ResumeRegistration(WithOperationID(ctx, "finish")); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(paths, []string{"/v1/accounts", ticketPath, ticketPath, registrationEmailPath, ticketPath, ticketPath}) {
		t.Fatalf("unexpected requests: %v", paths)
	}
	var lookups, commits, completions, tickets []string
	for _, event := range drainDiagnostics(stream) {
		requirePrivateDiagnostics(t, event, code, address, delivery.ID, issued.Secret, issued.Ticket)
		p := event.Payload()
		id, origin := p.Get("operation_id").Text(), p.Get("origin_operation_id").Text()
		switch event.Name() {
		case "account_refresh_attempt_completed":
			if id != "cached" || origin != "" {
				t.Fatalf("cached refresh %q claimed a registration retry for %q", id, origin)
			}
			continue
		case "account_registration_lookup_started":
			lookups = append(lookups, id)
		case "account_local_commit":
			if p.Get("change").Text() != string(sessionChange) {
				continue
			}
			commits = append(commits, id)
		case "account_command_completed", "account_registration_failed":
			completions = append(completions, id)
		case "account_ticket_issued":
			tickets = append(tickets, id)
		default:
			continue
		}
		if id == "verify" && origin != "" || id != "verify" && origin != "verify" {
			t.Fatalf("%s for %q linked to %q", event.Name(), id, origin)
		}
	}
	retries := []string{"check", "resend", "finish"}
	if !slices.Equal(lookups, retries) || !slices.Equal(commits, retries) ||
		!slices.Equal(completions, append([]string{"verify"}, retries...)) || !slices.Equal(tickets, []string{"finish"}) {
		t.Fatalf("lookups=%v commits=%v completions=%v tickets=%v", lookups, commits, completions, tickets)
	}
}

func TestRegistrationTraceEndsWithItsStep(t *testing.T) {
	for _, mode := range []string{"different setup", "new delivery", "negative lookup", "restart"} {
		t.Run(mode, func(t *testing.T) {
			cfg, issued := accountFixture(t)
			stream, err := diagnostics.NewStream(32, nil)
			if err != nil {
				t.Fatal(err)
			}
			cfg.Diagnostics = stream.Sink()
			cfg.Store = &MemoryStore{record: registrationWithCode(cfg, issued)}
			cfg.Client = clientFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path == "/v1/accounts" {
					return nil, context.DeadlineExceeded
				}
				return accountReply(t, http.StatusForbidden, fault{Kind: "denied", Reason: denialCredentials}), nil
			})
			ctx := t.Context()
			s := testService(t, cfg)
			if err := s.VerifyLatestEmailCode(WithOperationID(ctx, "original"), "code"); remoteOutcome(err) != Unconfirmed {
				t.Fatal(err)
			}
			switch mode {
			case "restart":
				s.Close()
				s = testService(t, cfg)
			case "negative lookup":
				if err := s.ResumeRegistration(WithOperationID(ctx, "negative")); !errors.Is(err, errSetupChanged) {
					t.Fatal(err)
				}
			default:
				if _, err := cfg.Store.Update(ctx, func(r Record) (Record, error) {
					if mode == "different setup" {
						r.SetupSecret = base64.RawURLEncoding.EncodeToString(make([]byte, 32))
					} else {
						r.Registration.Challenge.ID = "replacement"
						r.Registration.Challenge.DeliveryRevision++
					}
					return r, nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			if err := s.ResumeRegistration(WithOperationID(ctx, "fresh")); !errors.Is(err, errSetupChanged) {
				t.Fatal(err)
			}
			var checked bool
			for _, event := range drainDiagnostics(stream) {
				p := event.Payload()
				if p.Get("operation_id").Text() == "fresh" {
					if p.Get("origin_operation_id").Present() {
						t.Fatalf("%s inherited a retired origin", event.Name())
					}
					checked = checked || event.Name() == "account_registration_lookup_started"
				}
			}
			if !checked {
				t.Fatal("missing fresh lookup")
			}
		})
	}
}
