package account

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net"
	"net/http"
	"os"
	"reflect"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

type fullAccountStore struct{ Store }

func (store fullAccountStore) Update(ctx context.Context, apply func(Record) (Record, error)) (Record, error) {
	current, err := store.Load(ctx)
	if err != nil {
		return Record{}, err
	}
	next, err := apply(cloneRecord(current))
	if err != nil || reflect.DeepEqual(current, next) {
		return current, err
	}
	return Record{}, &fs.PathError{Op: "write", Path: "private.account.json", Err: syscall.ENOSPC}
}

// Rust consumes the same wire values. Exercise the command boundary here so
// a change in error composition cannot silently erase a recovery step.
func TestAccountFailureReceipts(t *testing.T) {
	data, err := os.ReadFile("../../testdata/network/account-failures.json")
	if err != nil {
		t.Fatal(err)
	}
	var want map[string]any
	if err := json.Unmarshal(data, &want); err != nil {
		t.Fatal(err)
	}

	config, issued := accountFixture(t)
	record := cachedRecord(issued)
	record.PendingEmail = PendingEmail{Address: "new@example.test", Challenge: Challenge{ID: "delivered", Mode: emailChallenge, DeliveryRevision: 1}}
	store := &MemoryStore{record: record}
	config.Store = fullAccountStore{store}
	var response *http.Response
	var requestErr error
	requests := 0
	config.Client = clientFunc(func(*http.Request) (*http.Response, error) {
		requests++
		return response, requestErr
	})
	service := testService(t, config)
	before, _ := service.Snapshot()
	ctx := t.Context()
	got := make(map[string]CommandFailure)
	check := func(name string, source *Service, err error) {
		t.Helper()
		if err == nil {
			t.Fatalf("%s unexpectedly succeeded", name)
		}
		current, _ := source.Snapshot()
		got[name] = ResolveCommandFailure(err, current)
	}

	issued.Username = "alice"
	response = accountReply(t, http.StatusOK, issued)
	check("password", service, service.SetPassword(ctx, before.Account, "alice", "test-password"))
	expected := before
	expected.Username = issued.Username
	if after, _ := service.Snapshot(); requests != 1 || !expected.Equal(after) {
		t.Fatalf("only the confirmed username should change: username=%q state=%s requests=%d", after.Username, after.State, requests)
	}

	response = accountReply(t, http.StatusOK, issued)
	check("login", service, service.Login(ctx, "alice", "test-password"))
	awaiting, _ := service.Snapshot()
	check("complete_login", service, service.CompleteLogin(ctx, awaiting.PendingLogin.ID))
	check("stale_cancel", service, service.CancelLogin(ctx, "previous-switch"))
	check("stale_profile", service, service.RefreshProfile(ctx, before.Account, "previous-device"))
	if requests != 2 {
		t.Fatalf("recovery or obsolete actions contacted the authority: requests=%d", requests)
	}
	response = accountReply(t, http.StatusOK, Profile{Revision: 1, Nickname: Nickname{Value: "Alice"}})
	check("nickname", service, service.SetNickname(ctx, before.Account, "Alice"))
	confirmed := Profile{Revision: 2, Nickname: Nickname{Value: "Alice"}, Email: record.PendingEmail.Address}
	response = accountReply(t, http.StatusOK, confirmed)
	check("profile_email", service, service.ConfirmProfileEmail(ctx, before.Account, "delivered", "code"))
	if status, _ := service.Snapshot(); status.Username != issued.Username || status.Profile != confirmed || status.Failure.Code != "" {
		t.Fatal("a confirmed edit must remain visible without switching the device")
	}
	if saved, err := store.Load(ctx); err != nil || saved.Profile != before.Profile || saved.Credential.Username != before.Username {
		t.Fatalf("unsaved changes reached the persistent account: %v", err)
	}

	response = accountReply(t, http.StatusServiceUnavailable, struct{}{})
	_, err = service.RefreshOnce(ctx)
	check("http", service, err)
	response = nil
	requestErr = &net.DNSError{Name: "private.invalid"}
	check("dns", service, service.RevokeCredential(ctx, before.Account, issued.Credential))
	requestErr = context.DeadlineExceeded
	check("nickname_reply_lost", service, service.SetNickname(ctx, before.Account, "Alice"))
	beforeDelivery := requests
	check("profile_delivery_reply_lost", service, service.RequestProfileEmail(ctx, before.Account, "new@example.test"))
	if requests != beforeDelivery+1 {
		t.Fatal("an uncertain delivery triggered another request")
	}
	check("reply_lost", service, service.RevokeCredential(ctx, before.Account, issued.Credential))
	sibling := issued.Credential
	sibling[0] ^= 1
	check("sibling_reply_lost", service, service.RevokeCredential(ctx, before.Account, sibling))
	requestErr = nil

	// The process remembers both the password change and the later
	// revocation even though neither could be saved.
	refusedEdit := func(name string, source *Service) {
		t.Helper()
		response = accountReply(t, http.StatusForbidden, fault{Kind: "denied", Reason: denialCredentialRevoked})
		check(name, source, source.SetNickname(ctx, before.Account, "Alice"))
	}
	refusedEdit("revoked_edit", service)
	refusedEdit("revoked_after_restart", testService(t, config))
	if status, _ := service.Snapshot(); status.State != Denied || status.Failure.Code != FailureCredentialRevoked {
		t.Fatal("a refused edit must invalidate cached authorization")
	}
	response = accountReply(t, http.StatusOK, struct{}{})
	check("revoke", service, service.RevokeCredential(ctx, before.Account, issued.Credential))
	if status, _ := service.Snapshot(); status.Failure.Code != FailureCredentialRevoked {
		t.Fatal("failed persistence undid the confirmed revocation")
	}
	response = accountReply(t, http.StatusForbidden, fault{Kind: "denied", Reason: denialCredentialRevoked})
	_, err = service.RefreshOnce(ctx)
	check("refusal", service, err)
	skewed := config
	skewed.Now = func() time.Time { return time.Unix(int64(issued.ExpiresAt)+1, 0) }
	response = accountReply(t, http.StatusOK, issued)
	skewedService := testService(t, skewed)
	check("clock", skewedService, skewedService.SetPassword(ctx, before.Account, "alice", "test-password"))

	setup := Record{Issuer: service.issuer(), SetupSecret: issued.Secret}
	config.Store = fullAccountStore{&MemoryStore{record: setup}}
	fresh := testService(t, config)
	// Only a scheduled refresh can promise an automatic retry for the same limit.
	limit := fault{Kind: "rate_limited", RetryAfter: 600}
	response = accountReply(t, http.StatusTooManyRequests, limit)
	_, err = fresh.RequestEmail(ctx, "new@example.test")
	check("email_limit", fresh, err)
	got["refresh_scheduled"] = scheduledRefreshReceipt(t, limit)
	response = accountReply(t, http.StatusOK, Challenge{ID: "delivery", Mode: emailChallenge, DeliveryRevision: 1, ExpiresAt: uint64(config.Now().Unix()) + 60})
	_, err = fresh.RequestEmail(ctx, "new@example.test")
	check("email_delivery", fresh, err)
	_, err = fresh.RequestEmail(ctx, "new@example.test")
	check("email_checkpoint", fresh, err)
	delivered := Challenge{ID: "delivered", Mode: emailChallenge, DeliveryRevision: 1, ExpiresAt: uint64(config.Now().Unix()) + 60}
	pending := setup
	pending.Proof = &Proof{Challenge: delivered}
	verifying := config
	verifying.Store = &MemoryStore{record: pending}
	waiting := testService(t, verifying)
	response = accountReply(t, http.StatusPreconditionRequired, fault{Kind: "verification", Challenge: delivered})
	mistyped := waiting.VerifyLatestEmailCode(ctx, "wrong")
	check("mistyped_code", waiting, mistyped)
	// The authority stops echoing the delivered challenge once the code is exhausted.
	prompt := Challenge{Mode: emailChallenge, ExpiresAt: delivered.ExpiresAt}
	response = accountReply(t, http.StatusPreconditionRequired, fault{Kind: "verification", Challenge: prompt})
	check("retired_code", waiting, waiting.VerifyLatestEmailCode(ctx, "wrong"))

	delivered.ID = "replacement"
	delivered.DeliveryRevision++
	response = accountReply(t, http.StatusOK, delivered)
	if _, err := waiting.RequestEmail(ctx, "new@example.test"); err != nil {
		t.Fatal(err)
	}
	check("superseded_code", waiting, mistyped)
	response, requestErr = nil, context.DeadlineExceeded
	check("verify_reply_lost", waiting, waiting.VerifyLatestEmailCode(ctx, "code"))
	check("resume_reply_lost", waiting, waiting.ResumeRegistration(ctx))
	// A second process starts from the unchanged setup record without any pending delivery.
	reopened := testService(t, config)
	check("register_reply_lost", reopened, reopened.Register(ctx))
	requestErr = nil
	response = accountReply(t, http.StatusOK, issued)
	check("registration", reopened, reopened.Register(ctx))

	config.Store = store
	replacement := cachedRecord(otherAccount(t, config, issued))
	config.Client = clientFunc(func(*http.Request) (*http.Response, error) {
		_, err := store.Update(ctx, func(Record) (Record, error) { return replacement, nil })
		return accountReply(t, http.StatusTooManyRequests, fault{Kind: "nickname_cooldown", Profile: Profile{Revision: 2}}), err
	})
	editor := testService(t, config)
	err = editor.SetNickname(ctx, before.Account, "another")
	if !errors.Is(err, ErrSuperseded) {
		t.Fatalf("switch lost: %v", err)
	}
	check("switched", editor, err)

	lookup, live := accountFixture(t)
	active := cachedRecord(live)
	active.Credential.Username = "alice"
	lookup.Store = &MemoryStore{record: active}
	lookup.Client = clientFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == ticketPath {
			return accountReply(t, http.StatusForbidden, fault{Kind: "denied", Reason: denialCredentialRevoked}), nil
		}
		return nil, context.DeadlineExceeded
	})
	unresolved := testService(t, lookup)
	selected, _ := unresolved.Snapshot()
	check("profile_check_revoked", unresolved, unresolved.SetNickname(ctx, selected.Account, "Alice"))
	got["password_revoked"] = passwordRevokedReceipt(t)
	got["login_published"] = loginPublicationReceipt(t, false)
	got["login_unconfirmed"] = loginPublicationReceipt(t, true)
	got["email_published"], got["registration_published"] = publishedRegistrationReceipts(t)
	wire, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	var actual map[string]any
	if err := json.Unmarshal(wire, &actual); err != nil {
		t.Fatal(err)
	}
	for name, expected := range want {
		if observed, ok := actual[name]; !ok || !reflect.DeepEqual(observed, expected) {
			t.Errorf("%s: got %v, want %v", name, observed, expected)
		}
		delete(actual, name)
	}
	for name := range actual {
		t.Errorf("missing shared contract for %s", name)
	}
}

func scheduledRefreshReceipt(t *testing.T, limit fault) CommandFailure {
	t.Helper()
	config, issued := accountFixture(t)
	var receipt CommandFailure
	synctest.Test(t, func(t *testing.T) {
		record := cachedRecord(issued)
		record.Ticket = ""
		config.Store = &MemoryStore{record: record}
		config.Client = clientFunc(func(*http.Request) (*http.Response, error) {
			return accountReply(t, http.StatusTooManyRequests, limit), nil
		})
		service := testService(t, config)
		defer service.ObserveAccount()()
		synctest.Wait()
		_, err := service.RefreshOnce(t.Context())
		status, _ := service.Snapshot()
		receipt = ResolveCommandFailure(err, status)
	})
	return receipt
}

func passwordRevokedReceipt(t *testing.T) CommandFailure {
	t.Helper()
	config, issued := accountFixture(t)
	store := &MemoryStore{record: cachedRecord(issued)}
	config.Store = store
	config.Client = clientFunc(func(*http.Request) (*http.Response, error) {
		_, err := store.Update(t.Context(), func(current Record) (Record, error) {
			current.Denial = denialCredentialRevoked
			return current, nil
		})
		issued.Username = "alice"
		return accountReply(t, http.StatusOK, issued), err
	})
	service := testService(t, config)
	before, _ := service.Snapshot()
	err := service.SetPassword(t.Context(), before.Account, "alice", "test-password")
	after, _ := service.Snapshot()
	got := ResolveCommandFailure(err, after)
	if got.Recovery != UseNewPassword || after.Recovery != SignInAgain {
		t.Fatalf("lost the new sign-in method: receipt=%s state=%s", got.Recovery, after.Recovery)
	}
	if got.Attempt != (Attempt{Operation: CommandPassword, Outcome: Confirmed}) || got.Code != FailureCredentialRevoked || after.State != Denied {
		t.Fatalf("lost the password change or replaced a newer denial: %+v, state %s", got, after.State)
	}
	return got
}

func TestAdmissionRetainsFailureClassification(t *testing.T) {
	config, _ := accountFixture(t)
	service := testService(t, config)
	issue := Failure{Code: FailureStorage, Storage: StorageFailure{Kind: StorageWriteFailed, Path: "private.account.json"}}
	service.transition(t.Context(), Record{}, StorageError, issue, config.Now())
	source := &Source{share: &ShareAuthorization{service: service}, address: "primary"}
	got := source.ReserveRegistrationAuthorization()
	if got.Cause == nil || got.Cause.Error() != string(FailureStorage) || DescribeFailure(got.Cause) != issue {
		t.Fatalf("unexpected admission failure: %+v", got)
	}
}
