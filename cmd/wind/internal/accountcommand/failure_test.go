package accountcommand

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/windshare/windshare/cmd/wind/internal/command"
	"github.com/windshare/windshare/engine/account"
)

type accountClient func(*http.Request) (*http.Response, error)

func (client accountClient) Do(request *http.Request) (*http.Response, error) {
	return client(request)
}

func reply(status int, body string) accountClient {
	return func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
	}
}

func savedAccount(t *testing.T) *account.MemoryStore {
	t.Helper()
	store := &account.MemoryStore{}
	_, err := store.Update(t.Context(), func(account.Record) (account.Record, error) {
		return account.Record{Credential: &account.Credential{Account: [16]byte{1}, ID: [16]byte{2}, Secret: "test-device"}}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func runAccount(t *testing.T, store account.Store, client accountClient, args ...string) string {
	t.Helper()
	service, err := account.New(account.Config{URL: "https://account.invalid", Root: [32]byte{1}, Store: store, Client: client})
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	out := &lines{}
	runner := Runner{Service: service, Output: out, Input: strings.NewReader("test-password\n")}
	want := command.ExitFailure
	if args[0] == "status" {
		want = command.ExitOK
	}
	if code := runner.Run(t.Context(), args); code != want {
		t.Fatalf("%v exit = %d, want %d: %s", args, code, want, out)
	}
	got := out.String()
	for _, raw := range []string{"test-password", "test-device", "account.invalid", "account authority:", "private-detail"} {
		if strings.Contains(got, raw) {
			t.Fatalf("%v exposed %q: %s", args, raw, got)
		}
	}
	return got
}

func TestCredentialRecoveryDependsOnAuthenticationMethod(t *testing.T) {
	client := reply(http.StatusForbidden, `{"kind":"denied","reason":"credentials"}`)
	got := runAccount(t, nil, client, "login", "alice", "--password-stdin")
	if !strings.Contains(got, "password") || strings.Contains(got, "device") {
		t.Fatalf("login did not identify password authentication: %s", got)
	}
	for _, args := range [][]string{{"refresh"}, {"revoke", "AAAAAAAAAAAAAAAAAAAAAA"}} {
		got = runAccount(t, savedAccount(t), client, args...)
		if strings.Contains(got, "password") || strings.Contains(got, "wind account login") || !strings.Contains(got, "--relay") {
			t.Fatalf("%v should recover the device credential: %s", args, got)
		}
	}
}

type failedUpdate struct {
	account.Store
	err error
}

func (store failedUpdate) Update(context.Context, func(account.Record) (account.Record, error)) (account.Record, error) {
	return account.Record{}, store.err
}

func TestRefreshReportsBothRevocationAndPersistenceFailure(t *testing.T) {
	client := reply(http.StatusForbidden, `{"kind":"denied","reason":"credential_revoked"}`)
	for _, test := range []struct {
		err  error
		hint string
	}{
		{&fs.PathError{Op: "open", Path: "account.json.lock", Err: fs.ErrPermission}, "account.json.lock"},
		{syscall.ENOSPC, "disk space"},
		{errors.New("private-detail"), "save"},
	} {
		got := runAccount(t, failedUpdate{savedAccount(t), test.err}, client, "refresh")
		if !strings.Contains(got, "revoked") || !strings.Contains(got, test.hint) || strings.Contains(got, "read the local account") {
			t.Fatalf("refresh lost a cause or blamed reads: %s", got)
		}
	}
}

func TestIssuerMismatchKeepsCredentialsAcrossCommands(t *testing.T) {
	path := filepath.Join(t.TempDir(), "account.json")
	const record = `{"issuer":"other","credential":{"secret":"test-device"}}`
	if err := os.WriteFile(path, []byte(record), 0600); err != nil {
		t.Fatal(err)
	}
	noRequest := func(*http.Request) (*http.Response, error) {
		t.Error("issuer mismatch reached the network")
		return nil, errors.New("unexpected request")
	}
	for _, args := range [][]string{
		{"status"}, {"refresh"}, {"register"}, {"email", "alice@example.test"}, {"verify", "123456"},
		{"login", "alice", "--password-stdin"}, {"password", "alice", "--password-stdin"}, {"revoke", "AAAAAAAAAAAAAAAAAAAAAA"},
	} {
		got := runAccount(t, account.FileStore{Path: path}, noRequest, args...)
		if !strings.Contains(got, "another service") || strings.Contains(got, "remove") || strings.Contains(got, "delete") {
			t.Fatalf("%v gave unsafe issuer guidance: %s", args, got)
		}
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != record {
		t.Fatalf("stored account changed: %v", err)
	}
}

func TestCommandFailureDoesNotPrintServiceDetails(t *testing.T) {
	dns := func(*http.Request) (*http.Response, error) {
		return nil, &url.Error{Op: "Post", URL: "https://private-detail@account.invalid", Err: &net.DNSError{Name: "private-detail"}}
	}
	for _, test := range []struct {
		action string
		client accountClient
		hint   string
	}{
		{"register", dns, "DNS"},
		{"refresh", dns, "DNS"},
		{"refresh", reply(http.StatusForbidden, `{"kind":"denied","reason":"account_blocked"}`), "blocked"},
		{"refresh", reply(http.StatusForbidden, `{"kind":"denied","reason":"private-detail"}`), "denied"},
		{"refresh", reply(http.StatusPreconditionRequired, `{"kind":"verification","reason":"private-detail"}`), "response"},
		{"refresh", reply(http.StatusInternalServerError, "private-detail"), "500"},
		{"refresh", reply(http.StatusOK, "private-detail"), "response"},
	} {
		var store account.Store
		if test.action == "refresh" {
			store = savedAccount(t)
		}
		got := runAccount(t, store, test.client, test.action)
		if !strings.Contains(got, test.hint) {
			t.Fatalf("%s missing %s: %s", test.action, test.hint, got)
		}
	}
	if got := failureMessage(fmt.Errorf("private-detail: %w", io.ErrUnexpectedEOF), account.Snapshot{}); strings.Contains(got, "private-detail") {
		t.Fatalf("unknown failure fell back to raw output: %q", got)
	}
}

func TestVerifyOnlyRequestsAnotherEmailWhenNeeded(t *testing.T) {
	for _, test := range []struct {
		status int
		kind   string
		renew  bool
	}{
		{http.StatusBadRequest, "email_code_rejected", true},
		{http.StatusTooManyRequests, "rate_limited", false},
	} {
		store := &account.MemoryStore{}
		_, err := store.Update(t.Context(), func(account.Record) (account.Record, error) {
			return account.Record{Proof: &account.Proof{Challenge: account.Challenge{Mode: "email", ID: "test-challenge"}}}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		got := runAccount(t, store, reply(test.status, fmt.Sprintf(`{"kind":%q}`, test.kind)), "verify", "123456")
		if strings.Contains(got, "wind account email") != test.renew {
			t.Fatalf("%s: %s", test.kind, got)
		}
	}
}

func TestStatusDoesNotReferUsersBackToStatus(t *testing.T) {
	store := savedAccount(t)
	if _, err := store.Update(t.Context(), func(record account.Record) (account.Record, error) {
		record.Denial = "unknown_account"
		record.Credential.Username = "alice"
		return record, nil
	}); err != nil {
		t.Fatal(err)
	}
	got := runAccount(t, store, nil, "status")
	if strings.Contains(got, "wind account status") || !strings.Contains(got, "wind account login") {
		t.Fatalf("no next step for unknown account: %s", got)
	}
}

func TestStatusOffersAnotherRelayForAutomaticAccounts(t *testing.T) {
	store := savedAccount(t)
	if _, err := store.Update(t.Context(), func(record account.Record) (account.Record, error) {
		record.Denial = "credential_revoked"
		return record, nil
	}); err != nil {
		t.Fatal(err)
	}
	got := runAccount(t, store, nil, "status")
	if strings.Contains(got, "wind account login") || !strings.Contains(got, "--relay") {
		t.Fatalf("account has no username for password login: %s", got)
	}
}

func TestStoragePathIsLocalToHumanOutput(t *testing.T) {
	path := filepath.Join(t.TempDir(), "private-location.account.json")
	if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	store := account.FileStore{Path: path}
	if text := runAccount(t, store, nil, "status"); !strings.Contains(text, path) {
		t.Fatalf("missing repair path: %q", text)
	}
	service, err := account.New(account.Config{URL: "https://account.invalid", Root: [32]byte{1}, Store: store})
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	var encoded strings.Builder
	runner := Runner{Service: service, JSONOutput: &encoded}
	if code := runner.Run(t.Context(), []string{"status", "--json"}); code != command.ExitOK {
		t.Fatal(code)
	}
	var status account.Snapshot
	if err := json.Unmarshal([]byte(encoded.String()), &status); err != nil || status.Failure.Storage.Kind != account.StorageInvalid ||
		strings.Contains(encoded.String(), filepath.Base(path)) {
		t.Fatalf("expected a path-free storage classification: %v %s", err, encoded.String())
	}
}

func TestConfirmedRevocationDoesNotRecommendRevokingAgain(t *testing.T) {
	store := failedUpdate{savedAccount(t), syscall.ENOSPC}
	got := runAccount(t, store, reply(http.StatusOK, "{}"), "revoke", "AgAAAAAAAAAAAAAAAAAAAA")
	if !strings.Contains(got, "revoked") || !strings.Contains(got, "disk space") || strings.Contains(got, "retry") {
		t.Fatalf("lost the confirmed change or suggested repeating it: %s", got)
	}
}

func TestStatusRendersScheduledRetry(t *testing.T) {
	status := account.Snapshot{
		State: account.Unavailable, Recovery: account.WaitForRetry,
		Failure: account.Failure{Code: account.FailureServiceResponse, HTTPStatus: http.StatusServiceUnavailable},
	}
	if got := Describe(status); !strings.Contains(got, "503") || !strings.Contains(got, "automatically") || strings.Contains(got, "Try again") {
		t.Fatalf("conflicting recovery instructions: %s", got)
	}
}

func TestDeliveredEmailPointsStraightToVerification(t *testing.T) {
	now := time.Unix(100, 0)
	calls := 0
	client := accountClient(func(request *http.Request) (*http.Response, error) {
		calls++
		if request.URL.Path != "/v1/accounts/email" {
			t.Fatalf("unexpected request to %s", request.URL.Path)
		}
		return reply(http.StatusOK, `{"mode":"email","id":"sent","expires_at":160}`)(request)
	})
	service, err := account.New(account.Config{URL: "https://account.invalid", Root: [32]byte{1}, Store: &account.MemoryStore{}, Client: client, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	out := &lines{}
	runner := Runner{Service: service, Output: out}
	for _, args := range [][]string{{"email", "alice@example.test"}, {"status"}, {"refresh"}} {
		out.Reset()
		runner.Run(t.Context(), args)
		if calls != 1 || !strings.Contains(out.String(), "wind account verify") || strings.Contains(out.String(), "wind account email") {
			t.Fatalf("%v: requests=%d, feedback=%s", args, calls, out)
		}
	}
	now = now.Add(time.Minute)
	out.Reset()
	runner.Run(t.Context(), []string{"status"})
	if calls != 1 || !strings.Contains(out.String(), "wind account email") || strings.Contains(out.String(), "wind account verify") {
		t.Fatalf("expired code: requests=%d, feedback=%s", calls, out)
	}
}

func TestNamedAccountRecoveryAfterRevocation(t *testing.T) {
	store := savedAccount(t)
	if _, err := store.Update(t.Context(), func(record account.Record) (account.Record, error) {
		record.Credential.Username = "alice"
		return record, nil
	}); err != nil {
		t.Fatal(err)
	}
	got := runAccount(t, store, reply(http.StatusForbidden, `{"kind":"denied","reason":"credential_revoked"}`), "refresh")
	if !strings.Contains(got, "wind account login") || strings.Contains(got, "--relay") {
		t.Fatalf("named account recovery: %s", got)
	}
}
