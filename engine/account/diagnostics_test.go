package account

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"slices"
	"testing"
	"time"

	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/serviceauthority"
)

func captureSlogForTest(t *testing.T) *bytes.Buffer {
	t.Helper()
	var output bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&output, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &output
}

func drainDiagnostics(stream *diagnostics.Stream) []diagnostics.Record {
	stream.Close()
	var records []diagnostics.Record
	for record := range stream.Records() {
		records = append(records, record)
	}
	return records
}

// Text returns only scalar strings. Inspect the serialized object so a leak
// in a nested field fails the test too.
func requirePrivateDiagnostics(t *testing.T, record diagnostics.Record, forbidden ...string) {
	t.Helper()
	encoded, err := json.Marshal([]diagnostics.Value{record.Payload(), record.Correlation()})
	if err != nil {
		t.Fatal(err)
	}
	for _, input := range forbidden {
		if input == "" || bytes.Contains(encoded, []byte(input)) {
			t.Fatalf("private input in %s", record.Name())
		}
	}
}

func TestAccountDiagnosticsCaptureLifecycleAndRenewalWithoutSlog(t *testing.T) {
	slogOutput := captureSlogForTest(t)
	stream, err := diagnostics.NewStream(64, nil)
	if err != nil {
		t.Fatal(err)
	}
	config, issued := accountFixture(t)
	config.Diagnostics = stream.Sink()

	calls := 0
	var secret string
	config.Client = clientFunc(func(request *http.Request) (*http.Response, error) {
		calls++
		reply := issued
		if calls == 1 {
			saved, err := config.Store.Load(request.Context())
			if err != nil {
				t.Fatal(err)
			}
			secret = saved.SetupSecret
		}
		reply.Secret = secret
		return accountReply(t, http.StatusOK, reply), nil
	})

	service := testService(t, config)
	if outcome, err := service.RefreshOnce(t.Context()); err != nil || outcome != RefreshSucceeded {
		t.Fatalf("initial refresh = %s, %v", outcome, err)
	}
	// Ready -> Ready renewal must still record ticket issuance for trace visibility.
	if outcome, err := service.RefreshOnce(t.Context()); err != nil || outcome != RefreshSucceeded {
		t.Fatalf("steady renewal = %s, %v", outcome, err)
	}
	service.Close()

	if slogOutput.Len() != 0 {
		t.Fatalf("account service bypassed diagnostics sink via slog: %s", slogOutput.String())
	}

	records := drainDiagnostics(stream)
	wantAccount := base64.RawURLEncoding.EncodeToString(issued.Account[:])
	wantCredential := base64.RawURLEncoding.EncodeToString(issued.Credential[:])
	var stateChanges, ticketIssues, attempts int
	for _, record := range records {
		requirePrivateDiagnostics(t, record, secret)
		switch record.Name() {
		case "account_state_changed":
			if record.Payload().Get("from").Text() == string(Pending) &&
				record.Payload().Get("to").Text() == string(Ready) &&
				record.Payload().Get("account").Text() == wantAccount &&
				record.Payload().Get("credential").Text() == wantCredential {
				stateChanges++
			}
		case "account_ticket_issued":
			if record.Payload().Get("account").Text() == wantAccount &&
				record.Payload().Get("credential").Text() == wantCredential &&
				record.Payload().Get("entitlement_version").Uint() == issued.Entitlement.Version &&
				record.Payload().Get("expires_at").Text() != "" &&
				record.Payload().Get("valid_until").Text() != "" {
				ticketIssues++
			}
		case "account_refresh_attempt_completed":
			if record.Payload().Get("outcome").Text() == string(RefreshSucceeded) {
				attempts++
			}
		}
	}
	if stateChanges != 1 || ticketIssues != 2 || attempts != 2 {
		t.Fatalf("diagnostics counts: stateChanges=%d ticketIssues=%d attempts=%d (total=%d)",
			stateChanges, ticketIssues, attempts, len(records))
	}
}

func TestAccountDiagnosticsCaptureRegistrationFallbackAndStorageErrorWithoutSlog(t *testing.T) {
	slogOutput := captureSlogForTest(t)
	stream, err := diagnostics.NewStream(64, nil)
	if err != nil {
		t.Fatal(err)
	}
	config, issued := accountFixture(t)
	config.Diagnostics = stream.Sink()
	challenge := Challenge{
		ID:        "work-1",
		Mode:      workChallenge,
		Bits:      4,
		ExpiresAt: uint64(config.Now().Unix()) + 60,
	}
	calls := 0
	config.Client = clientFunc(func(*http.Request) (*http.Response, error) {
		calls++
		switch calls {
		case 1:
			return accountReply(t, http.StatusPreconditionRequired, fault{Kind: "verification", Challenge: challenge}), nil
		case 2:
			return nil, &url.Error{Op: "Post", URL: "https://private-host.invalid", Err: &net.DNSError{Name: "private-host.invalid"}}
		default:
			return accountReply(t, http.StatusServiceUnavailable, fault{Kind: "unavailable", Reason: "busy"}), nil
		}
	})

	service := testService(t, config)
	if err := service.Register(t.Context()); err == nil {
		t.Fatal("expected registration network failure")
	}

	// Simulate an unavailable logged-in account falling back to an anonymous-capable node.
	service.mu.Lock()
	service.record = cachedRecord(issued)
	service.record.Ticket = ""
	service.state = Unavailable
	service.retryAt = config.Now().Add(time.Minute)
	service.nodes.put("https://node.example", &nodeState{
		key: [32]byte{1}, publicRelay: serviceauthority.RelayAnonymous, available: true, expires: config.Now().Add(time.Hour),
	})
	service.mu.Unlock()
	share := &ShareAuthorization{service: service}
	service.mu.Lock()
	share.credential = service.retainCredentialLocked(service.record)
	service.mu.Unlock()
	source := &Source{share: share, address: "https://node.example"}
	auth := source.ReserveRegistrationAuthorization()
	if auth.State != serviceauthority.AdmissionReady || auth.Bearer != "" {
		t.Fatalf("expected anonymous fallback, got %+v", auth)
	}
	auth.Reservation.Finish(serviceauthority.RegistrationMayHaveBeenSent)
	share.Close()
	service.Close()

	if slogOutput.Len() != 0 {
		t.Fatalf("account registration/fallback bypassed diagnostics sink via slog: %s", slogOutput.String())
	}

	seen := map[string]bool{}
	for _, record := range drainDiagnostics(stream) {
		requirePrivateDiagnostics(t, record, "private-host.invalid", challenge.ID)
		seen[record.Name()] = true
		if record.Name() == "account_registration_failed" {
			payload := record.Payload()
			if payload.Get("error_code").Text() != string(FailureUnreachable) || payload.Get("connection_issue").Text() != string(ConnectionDNS) {
				t.Fatalf("registration failure diagnostic = %s", payload.Text())
			}
		}
	}
	for _, want := range []string{
		"account_registration_challenge_received",
		"account_registration_verifying",
		"account_registration_submitting",
		"account_registration_failed",
		"account_share_anonymous_fallback",
	} {
		if !seen[want] {
			t.Fatalf("missing expected diagnostic event %q; saw %v", want, seen)
		}
	}
}

func TestRefreshDiagnosticsDistinguishAuthorityValidationFailures(t *testing.T) {
	for _, issue := range []ResponseIssue{ResponseFormat, ResponseExpired, ResponseSignature, ResponseRollback} {
		t.Run(string(issue), func(t *testing.T) {
			config, reply := accountFixture(t)
			saved := cachedRecord(reply)
			stream, err := diagnostics.NewStream(16, nil)
			if err != nil {
				t.Fatal(err)
			}
			config.Diagnostics = stream.Sink()
			switch issue {
			case ResponseFormat:
				reply.Certificate = "malformed"
			case ResponseExpired:
				config.Now = func() time.Time { return time.Unix(int64(reply.ExpiresAt), 0) }
			case ResponseSignature:
				reply.ExpiresAt++
			case ResponseRollback:
				saved.Certificate = nextCertificate(t)
			}
			config.Store = &MemoryStore{record: saved}
			config.Client = clientFunc(func(*http.Request) (*http.Response, error) {
				return accountReply(t, http.StatusOK, reply), nil
			})
			service := testService(t, config)
			if _, err := service.RefreshOnce(t.Context()); err == nil {
				t.Fatal("invalid authorization accepted")
			}
			service.Close()
			for _, event := range drainDiagnostics(stream) {
				if event.Name() != "account_refresh_attempt_completed" {
					continue
				}
				data := event.Payload()
				if data.Get("error_code").Text() != string(FailureServiceResponse) || data.Get("response_issue").Text() != string(issue) || data.Get("error").Text() != "" {
					t.Fatalf("unexpected refresh diagnostic: %s", data.Text())
				}
				return
			}
			t.Fatal("missing refresh diagnostic")
		})
	}
}
func TestUnsavedDeliveryRetirementDiagnosticsFollowOriginalCommand(t *testing.T) {
	cfg, issued := accountFixture(t)
	stream, err := diagnostics.NewStream(32, nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Diagnostics = stream.Sink()
	disk := &MemoryStore{record: cachedRecord(issued)}
	cfg.Store = fullAccountStore{disk}
	const address, challengeID, code = "private@example.test", "private-delivery", "private-verification-code"
	delivered := PendingEmail{Address: address, Challenge: Challenge{
		ID: challengeID, Mode: emailChallenge, DeliveryRevision: 7, ExpiresAt: uint64(cfg.Now().Unix()) + 60,
	}}
	replacement := PendingEmail{Address: address, Challenge: Challenge{
		ID: "private-replacement", Mode: emailChallenge, DeliveryRevision: 8, ExpiresAt: uint64(cfg.Now().Unix()) + 120,
	}}
	calls := 0
	cfg.Client = clientFunc(func(*http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return accountReply(t, http.StatusOK, delivered), nil
		}
		return accountReply(t, http.StatusBadRequest, fault{Kind: "email_code_incorrect"}), nil
	})
	s := testService(t, cfg)
	before, _ := s.Snapshot()
	ctx := WithOperationID(t.Context(), "delivery-1")
	if err := s.RequestProfileEmail(ctx, before.Account, address); DescribeFailure(err).Storage.Kind != StorageFull {
		t.Fatalf("expected a failed save, got %v", err)
	}
	if err := s.ConfirmProfileEmail(t.Context(), before.Account, challengeID, code); DescribeFailure(err).Code != FailureEmailCodeRejected || calls != 1 {
		t.Fatalf("unsaved delivery should not reach authority: %v, calls=%d", err, calls)
	}
	if _, err := disk.Update(ctx, func(r Record) (Record, error) {
		r.PendingEmail = replacement
		return r, nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.ReloadSelection(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := s.ConfirmProfileEmail(t.Context(), before.Account, replacement.Challenge.ID, code); DescribeFailure(err).Code != FailureEmailCodeIncorrect || calls != 2 {
		t.Fatalf("unexpected verification result: %v, calls=%d", err, calls)
	}
	s.Close()
	var phases []string
	for _, event := range drainDiagnostics(stream) {
		requirePrivateDiagnostics(t, event, address, challengeID, replacement.Challenge.ID, code, issued.Secret, issued.Ticket, "private.account.json")
		p := event.Payload()
		if p.Get("operation_id").Text() != "delivery-1" {
			continue
		}
		switch event.Name() {
		case "account_local_commit":
			if p.Get("published_revision").Present() {
				t.Fatal("failed save reported a published delivery")
			}
			phases = append(phases, p.Get("local_commit").Text())
		case "account_verification_retention_changed":
			phases = append(phases, p.Get("reason").Text())
		case "account_command_completed":
			if p.Get("operation").Text() != string(CommandRequestProfileEmail) || p.Get("remote_outcome").Text() != string(Confirmed) ||
				p.Get("storage_kind").Text() != string(StorageFull) {
				t.Fatal("lost the confirmed delivery or storage failure")
			}
			phases = append(phases, p.Get("recovery").Text())
		}
	}
	if !slices.Equal(phases, []string{"failed", "retained", string(RequestEmailCode), "replaced"}) {
		t.Fatalf("delivery lifecycle: %v", phases)
	}
}

func TestDenialDiagnosticsSeparateRefusalFromEffectiveRecovery(t *testing.T) {
	for _, race := range []string{"unchanged", "revoked", "switched", "registration"} {
		t.Run(race, func(t *testing.T) {
			cfg, issued := accountFixture(t)
			record := cachedRecord(issued)
			if race == "registration" {
				record = registrationWithCode(cfg, issued)
			}
			cfg.Store = &MemoryStore{record: record}
			stream, err := diagnostics.NewStream(16, nil)
			if err != nil {
				t.Fatal(err)
			}
			cfg.Diagnostics = stream.Sink()
			ctx := WithOperationID(t.Context(), "check")
			cfg.Client = clientFunc(func(*http.Request) (*http.Response, error) {
				if _, err := cfg.Store.Update(ctx, func(current Record) (Record, error) {
					switch race {
					case "revoked":
						current.Denial = denialCredentialRevoked
					case "switched":
						current = cachedRecord(otherAccount(t, cfg, issued))
						current.Denial = denialCredentialRevoked
					}
					return current, nil
				}); err != nil {
					t.Fatal(err)
				}
				return accountReply(t, http.StatusForbidden, fault{Kind: "denied", Reason: denialAccountBlocked}), nil
			})
			s := testService(t, cfg)
			if race == "registration" {
				err = s.ResumeRegistration(ctx)
			} else {
				_, err = s.RefreshOnce(ctx)
			}
			if DescribeFailure(err).Code != FailureAccountBlocked {
				t.Fatal("lost authority refusal")
			}
			current, _ := s.Snapshot()
			s.Close()
			var denial diagnostics.Value
			for _, event := range drainDiagnostics(stream) {
				requirePrivateDiagnostics(t, event, issued.Secret, issued.Ticket)
				if event.Name() == "account_authority_denied" {
					denial = event.Payload()
				}
			}
			if denial.Get("operation_id").Text() != "check" || denial.Get("error_code").Text() != string(FailureAccountBlocked) || denial.Get("can_recheck").Present() {
				t.Fatal("expected the original denial without inferred recovery")
			}
			if race == "switched" {
				if !denial.Get("selection_changed").Bool() || denial.Get("effective_error_code").Present() || denial.Get("effective_recovery").Present() {
					t.Fatal("attributed a different device's recovery to this request")
				}
				return
			}
			if current.Recovery == "" || denial.Get("effective_error_code").Text() != string(current.Failure.Code) ||
				denial.Get("effective_recovery").Text() != string(current.Recovery) {
				t.Fatalf("missing current decision %s / %s", current.Failure.Code, current.Recovery)
			}
		})
	}
}

func TestVerificationMergeDiagnosticsFollowSelection(t *testing.T) {
	cfg, issued := accountFixture(t)
	stream, err := diagnostics.NewStream(32, nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Diagnostics = stream.Sink()
	older := profileDelivery(cfg, "private-older", 3)
	current := profileDelivery(cfg, "private-current", 4)
	newer := profileDelivery(cfg, "private-newer", 5)
	record := cachedRecord(issued)
	record.PendingEmail = current
	cfg.Store = &MemoryStore{record: record}
	s := testService(t, cfg)
	ctx := WithOperationID(t.Context(), "reload")
	reload := func(pending PendingEmail, retired uint64) {
		t.Helper()
		if _, err := cfg.Store.Update(ctx, func(r Record) (Record, error) {
			r.PendingEmail, r.RetiredDeliveryRevision = pending, retired
			return r, nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := s.ReloadSelection(ctx); err != nil {
			t.Fatal(err)
		}
	}
	reload(current, 0)
	reload(older, 0)
	reload(newer, 0)
	reload(PendingEmail{}, 5)
	reload(newer, 0)
	status, _ := s.Snapshot()
	if status.PendingEmail != (PendingEmail{}) {
		t.Fatal("retired delivery became usable")
	}
	s.Close()
	type merge struct {
		memory, stored, effective uint64
		source, reason            string
	}
	var got []merge
	for _, event := range drainDiagnostics(stream) {
		requirePrivateDiagnostics(t, event, "private-", issued.Secret, issued.Ticket)
		if event.Name() != "account_verification_merged" {
			continue
		}
		p := event.Payload()
		if p.Get("operation_id").Text() != "reload" {
			t.Fatal("merge did not follow the operation")
		}
		got = append(got, merge{p.Get("memory_revision").Uint(), p.Get("stored_revision").Uint(),
			p.Get("effective_revision").Uint(), p.Get("source").Text(), p.Get("reason").Text()})
	}
	want := []merge{
		{4, 3, 4, "memory", "newer_revision"},
		{4, 5, 5, "store", "newer_revision"},
		{5, 5, 5, "store", "retired"},
		{5, 5, 5, "memory", "retired"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("merge decisions: %v", got)
	}
}

func TestVerificationCommitDiagnosticsOnlyReportPublishedChanges(t *testing.T) {
	cfg, issued := accountFixture(t)
	stream, err := diagnostics.NewStream(32, nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Diagnostics = stream.Sink()
	before := cachedRecord(issued)
	before.PendingEmail = profileDelivery(cfg, "private-first", 1)
	cfg.Store = &MemoryStore{record: before}
	s := testService(t, cfg)
	ctx := WithOperationID(t.Context(), "edit")
	// Another writer overtakes a resend. The rejected edit republishes
	// the observed record, so there is only one merge to explain.
	latest, err := cfg.Store.Update(ctx, func(r Record) (Record, error) {
		r.PendingEmail = profileDelivery(cfg, "private-latest", 3)
		return r, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	stale := verification{pending: profileDelivery(cfg, "private-late", 2)}
	if err := s.saveVerification(ctx, before, stale); !errors.Is(err, errSetupChanged) {
		t.Fatal("late reply should have lost to the stored delivery")
	}
	if err := s.saveVerification(ctx, latest, retireVerification(latest)); err != nil {
		t.Fatal(err)
	}
	s.Close()
	var merges, retirements int
	for _, event := range drainDiagnostics(stream) {
		requirePrivateDiagnostics(t, event, "private-", issued.Secret, issued.Ticket)
		p := event.Payload()
		switch event.Name() {
		case "account_verification_merged":
			merges++
		case "account_local_commit":
			if p.Get("local_commit").Text() == "superseded" && p.Get("published_revision").Present() {
				t.Fatal("stale delivery reported as published")
			}
			if p.Get("verification_change").Text() == "retired" && p.Get("previous_revision").Uint() == 3 && p.Get("published_revision").Uint() == 3 {
				retirements++
			}
		}
	}
	if merges != 1 || retirements != 1 {
		t.Fatalf("merges=%d retirements=%d", merges, retirements)
	}
}

func TestProfileCheckDiagnosticsSeparateTriggerFromResult(t *testing.T) {
	cfg, issued := accountFixture(t)
	stream, err := diagnostics.NewStream(32, nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Diagnostics = stream.Sink()
	cfg.Store = &MemoryStore{record: cachedRecord(issued)}
	cfg.Client = clientFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == ticketPath {
			return accountReply(t, http.StatusForbidden, fault{Kind: "denied", Reason: denialCredentialRevoked}), nil
		}
		return nil, context.DeadlineExceeded
	})
	s := testService(t, cfg)
	before, _ := s.Snapshot()
	if err := s.SetNickname(t.Context(), before.Account, "private-nickname"); remoteOutcome(err) != Unconfirmed {
		t.Fatal("authorization lookup must not settle the edit")
	}
	s.Close()
	var check, result diagnostics.Value
	for _, event := range drainDiagnostics(stream) {
		requirePrivateDiagnostics(t, event, "private-nickname", issued.Secret, issued.Ticket)
		switch event.Name() {
		case "account_profile_check_completed":
			check = event.Payload()
		case "account_command_completed":
			result = event.Payload()
		}
	}
	if id := check.Get("operation_id").Text(); id == "" || result.Get("operation_id").Text() != id ||
		check.Get("action").Text() != string(CommandNickname) || check.Get("trigger_connection_issue").Text() != string(ConnectionTimeout) ||
		check.Get("error_code").Text() != string(FailureCredentialRevoked) || check.Get("confirmed").Bool() ||
		result.Get("remote_outcome").Text() != string(Unconfirmed) || result.Get("recovery").Text() == "" {
		t.Fatal("unconfirmed edit, lookup failure and recovery must share an operation ID")
	}
}
